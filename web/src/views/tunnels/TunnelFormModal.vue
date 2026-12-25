<script setup lang="ts">
import { CheckCircle2, ChevronDown, ChevronRight, ShieldCheck } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCheckbox,
  NDynamicTags,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NInputNumber,
  NModal,
  NRadio,
  NRadioGroup,
  NSelect,
  NSpace,
  NSwitch,
  useMessage,
  type SelectOption,
} from 'naive-ui'
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { api, ApiError, getFieldErrors, isNotImplemented, unwrap, type Schemas } from '@/api/client'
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
  reloaded: [tunnel: Tunnel]
}>()

const router = useRouter()
const message = useMessage()

const saving = ref(false)
const checking = ref(false)
const submitError = ref<unknown>(null)
const checkError = ref<unknown>(null)
const checkResult = ref<TunnelCheckResult | null>(null)
const advancedExpanded = ref(false)

interface AutoMergedField {
  label: string
  from: string
  to: string
}

interface ConflictMergeItem {
  key: string
  label: string
  latestDisplay: string
  mineDisplay: string
  choice: 'latest' | 'mine'
  applyChoice: (choice: 'latest' | 'mine') => void
}

const staleObjectError = ref(false)
const staleFetchError = ref<unknown>(null)
const staleResolutionPending = ref(false)
const autoMergedFields = ref<AutoMergedField[]>([])
const mergeConflicts = ref<ConflictMergeItem[]>([])
const staleHasUnreadableNotice = ref(false)
const reloadingLatest = ref(false)
const reloadedNotice = ref<string | null>(null)
const baselineTunnel = ref<Tunnel | null>(null)
const latestFetchedTunnel = ref<Tunnel | null>(null)
const groupPeers = ref<Tunnel[]>([])
const lbGroupMismatchPeers = ref<Array<{ id: string; name?: string; message: string }>>([])

const groupConfirmOpen = ref(false)
const groupConfirmTitle = ref('')
const groupConfirmFieldsText = ref('')
const groupConfirmPeers = ref<string[]>([])
let groupConfirmResolve: ((ok: boolean) => void) | null = null

const allFrpcList = ref<Frpc[]>([])
const frpcLoaded = ref(false)
const frpcLoading = ref(false)
const frpcError = ref<unknown>(null)
let frpcSeq = 0
let groupPeersSeq = 0
let checkEpoch = 0
let suppressDirtyWatch = false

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
const effectiveUsePlugin = computed(() => typeMeta.value.supportsPlugin && form.use_plugin)
const activeBaseline = computed(() => baselineTunnel.value ?? props.editing)

const samePluginAsOriginal = computed(
  () =>
    isEdit.value &&
    Boolean(props.editing?.options?.plugin) &&
    effectiveUsePlugin.value &&
    form.plugin_type === props.editing?.options?.plugin?.type,
)

const pluginHeadersWereCleared = computed(
  () =>
    isEdit.value &&
    Boolean(props.editing?.options?.plugin) &&
    (!effectiveUsePlugin.value || form.plugin_type !== props.editing?.options?.plugin?.type),
)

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
  return activeBaseline.value?.secrets_set?.includes(name) ?? false
}

const canKeepExistingHttpPassword = computed(
  () =>
    isEdit.value &&
    hasSecretSet('http_password') &&
    typeMeta.value.supportsHttpAuth &&
    Boolean(form.http_user.trim()),
)

const canKeepExistingLbGroupKey = computed(() => {
  if (!isEdit.value || !hasSecretSet('lb_group_key') || !typeMeta.value.supportsLbGroup) {
    return false
  }
  const origGroup = (activeBaseline.value?.lb_group ?? '').trim()
  const curGroup = form.lb_group.trim()
  return Boolean(origGroup) && curGroup === origGroup
})

const canKeepExistingPluginPassword = computed(
  () =>
    samePluginAsOriginal.value &&
    hasSecretSet('plugin_password') &&
    isPluginFieldAllowed('plugin_password') &&
    (!isPluginFieldAllowed('username') || Boolean(form.plugin_username.trim())),
)

const willAutoClearItems = computed<string[]>(() => {
  const base = activeBaseline.value
  if (!base) return []
  const items: string[] = []
  const pluginPwWasSet = hasSecretSet('plugin_password')
  const pluginHeadersWereSet = base.header_names?.plugin_request_headers ?? []
  const lbKeyWasSet = hasSecretSet('lb_group_key')
  const httpPwWasSet = hasSecretSet('http_password')

  if (pluginPwWasSet) {
    if (!effectiveUsePlugin.value) {
      items.push('原插件口令（plugin_password，停用插件后自动清除）')
    } else if (form.plugin_type !== base.options?.plugin?.type) {
      if (!isPluginFieldAllowed('plugin_password') || !form.plugin_password.trim()) {
        items.push('原插件口令（plugin_password，更换插件类型后自动清除）')
      }
    } else if (
      isPluginFieldAllowed('username') &&
      Boolean(base.options?.plugin?.username) &&
      !form.plugin_username.trim() &&
      !form.plugin_password.trim()
    ) {
      items.push('原插件口令（plugin_password，清空插件用户名后自动清除）')
    }
  }

  if (pluginHeadersWereSet.length > 0) {
    if (!effectiveUsePlugin.value || !isPluginFieldAllowed('plugin_request_headers')) {
      items.push(`原插件请求头（${pluginHeadersWereSet.join(', ')}）`)
    } else if (form.plugin_type !== base.options?.plugin?.type) {
      const remaining = pluginHeadersWereSet.filter(
        (name) => pluginHeadersState.value.existing[name]?.action !== 'override',
      )
      if (remaining.length > 0) {
        items.push(`更换插件后将清除原插件请求头（${remaining.join(', ')}）`)
      }
    }
  }

  if (
    httpPwWasSet &&
    typeMeta.value.supportsHttpAuth &&
    Boolean(base.options?.http_user) &&
    !form.http_user.trim() &&
    !form.http_password.trim()
  ) {
    items.push('原 HTTP 认证密码（http_password，清空用户名后自动清除）')
  }

  if (lbKeyWasSet) {
    if (!typeMeta.value.supportsLbGroup || !form.lb_group.trim()) {
      items.push('负载均衡组密钥（lb_group_key，离开分组后自动清除）')
    } else if (
      Boolean(base.lb_group?.trim()) &&
      form.lb_group.trim() !== (base.lb_group ?? '').trim() &&
      !form.lb_group_key.trim()
    ) {
      items.push('原负载均衡组密钥（lb_group_key，更换分组后自动清除）')
    }
  }
  return items
})

const isStayingInExistingGroup = computed(() => {
  const base = activeBaseline.value
  if (!isEdit.value || !base) return false
  const orig = (base.lb_group ?? '').trim()
  return Boolean(orig) && form.lb_group.trim() === orig
})

function sameStringArray(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false
  }
  return true
}

const changedSharedFields = computed<string[]>(() => {
  const base = activeBaseline.value
  if (!isStayingInExistingGroup.value || !base) return []
  const changed: string[] = []
  if (base.type === 'tcp' && (form.remote_port ?? null) !== (base.remote_port ?? null)) {
    changed.push('远程端口（remote_port）')
  }
  if (base.type === 'http' || base.type === 'https' || base.type === 'tcpmux') {
    const nextDomains = form.custom_domains
      .map((d) => d.trim().toLowerCase())
      .filter(Boolean)
      .sort()
    const prevDomains = [...(base.custom_domains ?? [])].map((d) => d.trim().toLowerCase()).sort()
    if (!sameStringArray(nextDomains, prevDomains)) {
      changed.push('自定义域名（custom_domains）')
    }
    const nextSub = form.subdomain.trim().toLowerCase() || null
    const prevSub = base.subdomain ? base.subdomain.trim().toLowerCase() : null
    if (nextSub !== prevSub) {
      changed.push('子域名（subdomain）')
    }
  }
  if (base.type === 'http') {
    const nextLocs = form.locations.map((s) => s.trim()).filter(Boolean)
    if (!sameStringArray(nextLocs, base.options?.locations ?? [])) {
      changed.push('URL 路径前缀（locations）')
    }
    if (form.host_header_rewrite.trim() !== (base.options?.host_header_rewrite ?? '')) {
      changed.push('Host 重写（host_header_rewrite）')
    }
    if (buildHeaderValues(requestHeadersState.value)) {
      changed.push('自定义请求头（request_headers）')
    }
    if (buildHeaderValues(responseHeadersState.value)) {
      changed.push('自定义响应头（response_headers）')
    }
  }
  if (base.type === 'http' || base.type === 'tcpmux') {
    if (form.http_user.trim() !== (base.options?.http_user ?? '')) {
      changed.push('HTTP 用户名（http_user）')
    }
    const pwClearedByEmptyUser =
      hasSecretSet('http_password') &&
      Boolean(base.options?.http_user) &&
      !form.http_user.trim()
    if (form.clear_http_password || form.http_password.trim() || pwClearedByEmptyUser) {
      changed.push('HTTP 认证密码（http_password）')
    }
    if (form.route_by_http_user.trim() !== (base.options?.route_by_http_user ?? '')) {
      changed.push('按 HTTP 用户路由（route_by_http_user）')
    }
  }
  if (form.clear_lb_group_key || form.lb_group_key.trim()) {
    changed.push('负载均衡组密钥（lb_group_key）')
  }
  return changed
})

function formatPeerDisplay(id: string): string {
  const peer = groupPeers.value.find((t) => t.id === id)
  return peer ? `${peer.name}（连接：${peer.frpc_name} · ${peer.id}）` : id
}

async function loadGroupPeers(target: Tunnel) {
  const seq = ++groupPeersSeq
  if (!(target.lb_group ?? '').trim()) {
    groupPeers.value = []
    return
  }
  try {
    const items: Tunnel[] = []
    let page = 1
    while (true) {
      const res = await unwrap(
        api.GET('/tunnels', {
          params: {
            query: {
              frps_id: target.frps_id,
              type: target.type,
              page,
              page_size: 100,
            },
          },
        }),
      )
      if (seq !== groupPeersSeq) return
      items.push(...res.items)
      if (items.length >= res.total || res.items.length === 0) break
      page += 1
    }
    if (seq !== groupPeersSeq) return
    groupPeers.value = items.filter(
      (t) => t.id !== target.id && t.lb_group === target.lb_group,
    )
  } catch {
    if (seq === groupPeersSeq) groupPeers.value = []
  }
}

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

function applyEditingValues(e: Tunnel) {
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

  if (opts.plugin && getTunnelTypeMeta(e.type).supportsPlugin) {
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
}

function resetForm() {
  suppressDirtyWatch = true
  checkEpoch += 1
  submitError.value = null
  checkError.value = null
  checkResult.value = null
  staleObjectError.value = false
  staleFetchError.value = null
  staleResolutionPending.value = false
  autoMergedFields.value = []
  mergeConflicts.value = []
  staleHasUnreadableNotice.value = false
  latestFetchedTunnel.value = null
  reloadedNotice.value = null
  lbGroupMismatchPeers.value = []
  advancedExpanded.value = false

  if (props.editing) {
    baselineTunnel.value = props.editing
    applyEditingValues(props.editing)
  } else {
    baselineTunnel.value = null
    groupPeers.value = []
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
  suppressDirtyWatch = false
}

watch(
  () => props.show,
  (open) => {
    if (open) {
      resetForm()
      if (props.editing) {
        void loadGroupPeers(props.editing)
      } else {
        void loadFrpcList()
      }
    } else {
      checkEpoch += 1
      groupPeersSeq += 1
      groupPeers.value = []
      staleObjectError.value = false
      staleFetchError.value = null
      staleResolutionPending.value = false
      autoMergedFields.value = []
      mergeConflicts.value = []
      latestFetchedTunnel.value = null
      lbGroupMismatchPeers.value = []
      resolveGroupConfirm(false)
      suppressDirtyWatch = true
      form.secret_key = ''
      form.http_password = ''
      form.lb_group_key = ''
      form.plugin_password = ''
      suppressDirtyWatch = false
    }
  },
  { immediate: true },
)

watch(
  () => typeMeta.value.supportsPlugin,
  (ok) => {
    if (!ok) form.use_plugin = false
  },
)

watch(canKeepExistingHttpPassword, (ok) => {
  if (!ok) form.clear_http_password = false
})

watch(canKeepExistingLbGroupKey, (ok) => {
  if (!ok) form.clear_lb_group_key = false
})

watch(canKeepExistingPluginPassword, (ok) => {
  if (!ok) form.clear_plugin_password = false
})

// 任意表单内容变化时作废检查结果、已有报错与先前的整组确认/不一致状态，避免跳过重新检查与确认
watch(
  () =>
    JSON.stringify([
      form,
      requestHeadersState.value,
      responseHeadersState.value,
      pluginHeadersState.value,
    ]),
  () => {
    if (suppressDirtyWatch) return
    checkEpoch += 1
    checkResult.value = null
    lbGroupMismatchPeers.value = []
    reloadedNotice.value = null
    if (!staleResolutionPending.value) {
      submitError.value = null
      checkError.value = null
    }
  },
  { flush: 'sync' },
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
  if (!effectiveUsePlugin.value && form.health_check_type) {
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
  if (effectiveUsePlugin.value) {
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
    if (canKeepExistingHttpPassword.value && form.clear_http_password) {
      secrets.http_password = ''
    } else if (form.http_password.trim()) {
      secrets.http_password = form.http_password.trim()
    }
  }
  if (typeMeta.value.supportsLbGroup && form.lb_group.trim()) {
    if (canKeepExistingLbGroupKey.value && form.clear_lb_group_key) {
      secrets.lb_group_key = ''
    } else if (form.lb_group_key.trim()) {
      secrets.lb_group_key = form.lb_group_key.trim()
    }
  }

  if (typeMeta.value.supportsHostRewrite) {
    const reqHeaders = buildHeaderValues(requestHeadersState.value)
    const respHeaders = buildHeaderValues(responseHeadersState.value)
    if (reqHeaders) secrets.request_headers = reqHeaders
    if (respHeaders) secrets.response_headers = respHeaders
  }

  if (effectiveUsePlugin.value) {
    if (isPluginFieldAllowed('plugin_password')) {
      if (canKeepExistingPluginPassword.value && form.clear_plugin_password) {
        secrets.plugin_password = ''
      } else if (form.plugin_password.trim()) {
        secrets.plugin_password = form.plugin_password.trim()
      }
    }

    if (isPluginFieldAllowed('plugin_request_headers')) {
      const pHeaders = samePluginAsOriginal.value
        ? buildHeaderValues(pluginHeadersState.value)
        : buildHeaderValues({
            existing: Object.fromEntries(
              Object.entries(pluginHeadersState.value.existing).filter(
                ([, entry]) => entry.action === 'override',
              ),
            ),
            added: pluginHeadersState.value.added,
          })
      if (pHeaders) secrets.plugin_request_headers = pHeaders
    }
  }

  return Object.keys(secrets).length > 0 ? secrets : undefined
}

function buildCheckBody(applyToGroup = false): Schemas['TunnelCheckRequest'] {
  const body: Schemas['TunnelCheckRequest'] = {
    frpc_id: form.frpc_id,
    type: form.type,
    options: buildOptions(),
  }
  if (props.editing) body.exclude_tunnel_id = props.editing.id
  if (form.name.trim()) body.name = form.name.trim()
  if (typeMeta.value.supportsRemotePort) {
    body.remote_port = form.remote_port
  }
  if (typeMeta.value.supportsDomain) {
    body.custom_domains = form.custom_domains.map((d) => d.trim()).filter(Boolean)
    body.subdomain = form.subdomain.trim() || null
  }
  if (typeMeta.value.supportsLbGroup) {
    body.lb_group = form.lb_group.trim()
  }
  if (applyToGroup) {
    body.apply_to_group = true
  }
  return body
}

type JsonLike = unknown

function normalizedDomainList(domains: string[]): string[] {
  return [...domains.map((d) => d.trim().toLowerCase()).filter(Boolean)].sort()
}

function canonicalTunnelOptions(opts: TunnelOptions | undefined | null): TunnelOptions {
  const o = opts ?? {}
  const out: TunnelOptions = {}
  if (o.use_encryption) out.use_encryption = true
  if (o.use_compression) out.use_compression = true
  if (o.bandwidth_limit?.trim()) {
    out.bandwidth_limit = o.bandwidth_limit.trim()
    out.bandwidth_limit_mode = o.bandwidth_limit_mode || 'client'
  }
  if (o.proxy_protocol_version) out.proxy_protocol_version = o.proxy_protocol_version
  if (o.health_check?.type) {
    const hc: NonNullable<TunnelOptions['health_check']> = { type: o.health_check.type }
    if (o.health_check.timeout_seconds != null) hc.timeout_seconds = o.health_check.timeout_seconds
    if (o.health_check.max_failed != null) hc.max_failed = o.health_check.max_failed
    if (o.health_check.interval_seconds != null) hc.interval_seconds = o.health_check.interval_seconds
    if (o.health_check.type === 'http' && o.health_check.path?.trim()) {
      hc.path = o.health_check.path.trim()
    }
    out.health_check = hc
  }
  const locs = (o.locations ?? []).map((s) => s.trim()).filter(Boolean)
  if (locs.length > 0) out.locations = locs
  if (o.http_user?.trim()) out.http_user = o.http_user.trim()
  if (o.host_header_rewrite?.trim()) out.host_header_rewrite = o.host_header_rewrite.trim()
  if (o.route_by_http_user?.trim()) out.route_by_http_user = o.route_by_http_user.trim()
  if (o.plugin?.type) {
    const p: NonNullable<TunnelOptions['plugin']> = { type: o.plugin.type }
    if (o.plugin.local_addr?.trim()) p.local_addr = o.plugin.local_addr.trim()
    if (o.plugin.local_path?.trim()) p.local_path = o.plugin.local_path.trim()
    if (o.plugin.strip_prefix?.trim()) p.strip_prefix = o.plugin.strip_prefix.trim()
    if (o.plugin.unix_path?.trim()) p.unix_path = o.plugin.unix_path.trim()
    if (o.plugin.username?.trim()) p.username = o.plugin.username.trim()
    if (o.plugin.host_header_rewrite?.trim()) p.host_header_rewrite = o.plugin.host_header_rewrite.trim()
    if (typeof o.plugin.enable_http2 === 'boolean') p.enable_http2 = o.plugin.enable_http2
    if (o.plugin.crt_path?.trim()) p.crt_path = o.plugin.crt_path.trim()
    if (o.plugin.key_path?.trim()) p.key_path = o.plugin.key_path.trim()
    out.plugin = p
  }
  return out
}

function canonicalEq(a: JsonLike, b: JsonLike): boolean {
  return JSON.stringify(a) === JSON.stringify(b)
}

function fmtScalar(v: JsonLike): string {
  if (v === null || v === undefined || v === '') return '空'
  if (typeof v === 'boolean') return v ? '是' : '否'
  if (Array.isArray(v)) return v.length > 0 ? v.join(', ') : '空'
  if (typeof v === 'object') return JSON.stringify(v)
  return String(v)
}

interface MergeFieldSpec<V> {
  key: string
  label: string
  applicable?: () => boolean
  fromForm: () => V
  fromTunnel: (t: Tunnel) => V
  applyToForm: (v: V) => void
  format?: (v: V) => string
}

function buildMergeSpecs(): Array<MergeFieldSpec<JsonLike>> {
  return [
    {
      key: 'name',
      label: '隧道名称',
      fromForm: () => form.name.trim(),
      fromTunnel: (t) => t.name ?? '',
      applyToForm: (v) => {
        form.name = String(v ?? '')
      },
    },
    {
      key: 'enabled',
      label: '启用状态',
      fromForm: () => form.enabled,
      fromTunnel: (t) => t.enabled,
      applyToForm: (v) => {
        form.enabled = Boolean(v)
      },
      format: (v) => (v ? '启用' : '停用'),
    },
    {
      key: 'use_plugin',
      label: '使用客户端插件',
      applicable: () => typeMeta.value.supportsPlugin,
      fromForm: () => effectiveUsePlugin.value,
      fromTunnel: (t) => Boolean(t.options?.plugin && getTunnelTypeMeta(t.type).supportsPlugin),
      applyToForm: (v) => {
        form.use_plugin = Boolean(v)
      },
      format: (v) => (v ? '启用插件' : '直连本地端口'),
    },
    {
      key: 'local_ip',
      label: '本地地址',
      fromForm: () => (effectiveUsePlugin.value ? '' : form.local_ip.trim() || '127.0.0.1'),
      fromTunnel: (t) => (t.options?.plugin ? '' : t.local_ip || '127.0.0.1'),
      applyToForm: (v) => {
        form.local_ip = String(v || '127.0.0.1')
      },
    },
    {
      key: 'local_port',
      label: '本地端口',
      fromForm: () => (effectiveUsePlugin.value ? null : form.local_port),
      fromTunnel: (t) => (t.options?.plugin ? null : (t.local_port ?? null)),
      applyToForm: (v) => {
        form.local_port = typeof v === 'number' ? v : null
      },
    },
    {
      key: 'remote_port',
      label: '远程端口',
      applicable: () => typeMeta.value.supportsRemotePort,
      fromForm: () => form.remote_port,
      fromTunnel: (t) => t.remote_port ?? null,
      applyToForm: (v) => {
        form.remote_port = typeof v === 'number' ? v : null
      },
    },
    {
      key: 'custom_domains',
      label: '自定义域名',
      applicable: () => typeMeta.value.supportsDomain,
      fromForm: () => normalizedDomainList(form.custom_domains),
      fromTunnel: (t) => normalizedDomainList(t.custom_domains ?? []),
      applyToForm: (v) => {
        form.custom_domains = Array.isArray(v) ? v.map(String) : []
      },
    },
    {
      key: 'subdomain',
      label: '子域名',
      applicable: () => typeMeta.value.supportsDomain,
      fromForm: () => form.subdomain.trim().toLowerCase() || null,
      fromTunnel: (t) => (t.subdomain ? t.subdomain.trim().toLowerCase() : null),
      applyToForm: (v) => {
        form.subdomain = typeof v === 'string' ? v : ''
      },
    },
    {
      key: 'lb_group',
      label: '负载均衡组',
      applicable: () => typeMeta.value.supportsLbGroup,
      fromForm: () => form.lb_group.trim(),
      fromTunnel: (t) => (t.lb_group ?? '').trim(),
      applyToForm: (v) => {
        form.lb_group = String(v ?? '')
      },
    },
    {
      key: 'remark',
      label: '备注',
      fromForm: () => form.remark.trim(),
      fromTunnel: (t) => (t.remark ?? '').trim(),
      applyToForm: (v) => {
        form.remark = String(v ?? '')
      },
    },
    {
      key: 'locations',
      label: 'URL 路径前缀',
      applicable: () => typeMeta.value.supportsLocations,
      fromForm: () => form.locations.map((s) => s.trim()).filter(Boolean),
      fromTunnel: (t) => (t.options?.locations ?? []).map((s) => s.trim()).filter(Boolean),
      applyToForm: (v) => {
        form.locations = Array.isArray(v) ? v.map(String) : []
      },
    },
    {
      key: 'host_header_rewrite',
      label: 'Host 重写',
      applicable: () => typeMeta.value.supportsHostRewrite,
      fromForm: () => form.host_header_rewrite.trim(),
      fromTunnel: (t) => t.options?.host_header_rewrite ?? '',
      applyToForm: (v) => {
        form.host_header_rewrite = String(v ?? '')
      },
    },
    {
      key: 'http_user',
      label: 'HTTP 用户名',
      applicable: () => typeMeta.value.supportsHttpAuth,
      fromForm: () => form.http_user.trim(),
      fromTunnel: (t) => t.options?.http_user ?? '',
      applyToForm: (v) => {
        form.http_user = String(v ?? '')
      },
    },
    {
      key: 'route_by_http_user',
      label: '按 HTTP 用户路由',
      applicable: () => typeMeta.value.supportsHttpAuth,
      fromForm: () => form.route_by_http_user.trim(),
      fromTunnel: (t) => t.options?.route_by_http_user ?? '',
      applyToForm: (v) => {
        form.route_by_http_user = String(v ?? '')
      },
    },
    {
      key: 'use_encryption',
      label: '传输加密',
      fromForm: () => form.use_encryption,
      fromTunnel: (t) => Boolean(t.options?.use_encryption),
      applyToForm: (v) => {
        form.use_encryption = Boolean(v)
      },
    },
    {
      key: 'use_compression',
      label: '传输压缩',
      fromForm: () => form.use_compression,
      fromTunnel: (t) => Boolean(t.options?.use_compression),
      applyToForm: (v) => {
        form.use_compression = Boolean(v)
      },
    },
    {
      key: 'bandwidth_limit',
      label: '带宽限制',
      fromForm: () => (form.bandwidth_limit.trim() ? `${form.bandwidth_limit.trim()} (${form.bandwidth_limit_mode})` : ''),
      fromTunnel: (t) =>
        t.options?.bandwidth_limit?.trim()
          ? `${t.options.bandwidth_limit.trim()} (${t.options.bandwidth_limit_mode || 'client'})`
          : '',
      applyToForm: (v) => {
        const s = String(v ?? '')
        if (!s) {
          form.bandwidth_limit = ''
          form.bandwidth_limit_mode = 'client'
        } else {
          const m = s.match(/^(.+)\s+\((client|server)\)$/)
          form.bandwidth_limit = m ? m[1]! : s
          form.bandwidth_limit_mode = m?.[2] === 'server' ? 'server' : 'client'
        }
      },
    },
    {
      key: 'proxy_protocol_version',
      label: 'Proxy Protocol',
      fromForm: () => form.proxy_protocol_version,
      fromTunnel: (t) => t.options?.proxy_protocol_version ?? '',
      applyToForm: (v) => {
        form.proxy_protocol_version = v === 'v1' || v === 'v2' ? v : ''
      },
    },
    {
      key: 'health_check',
      label: '健康检查',
      fromForm: () => canonicalTunnelOptions(buildOptions()).health_check ?? null,
      fromTunnel: (t) => canonicalTunnelOptions(t.options).health_check ?? null,
      applyToForm: (v) => {
        const hc = v as TunnelOptions['health_check'] | null
        form.health_check_type = hc?.type ?? ''
        form.health_check_timeout = hc?.timeout_seconds ?? null
        form.health_check_max_failed = hc?.max_failed ?? null
        form.health_check_interval = hc?.interval_seconds ?? null
        form.health_check_path = hc?.path ?? ''
      },
    },
    {
      key: 'plugin',
      label: '客户端插件配置',
      applicable: () => typeMeta.value.supportsPlugin,
      fromForm: () => canonicalTunnelOptions(buildOptions()).plugin ?? null,
      fromTunnel: (t) => canonicalTunnelOptions(t.options).plugin ?? null,
      applyToForm: (v) => {
        const p = v as TunnelOptions['plugin'] | null
        if (!p) {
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
        } else {
          form.use_plugin = true
          form.plugin_type = p.type
          form.plugin_local_addr = p.local_addr ?? ''
          form.plugin_local_path = p.local_path ?? ''
          form.plugin_strip_prefix = p.strip_prefix ?? ''
          form.plugin_unix_path = p.unix_path ?? ''
          form.plugin_username = p.username ?? ''
          form.plugin_host_header_rewrite = p.host_header_rewrite ?? ''
          form.plugin_enable_http2 =
            p.enable_http2 === true ? 'true' : p.enable_http2 === false ? 'false' : 'default'
          form.plugin_crt_path = p.crt_path ?? ''
          form.plugin_key_path = p.key_path ?? ''
        }
      },
    },
  ]
}

function runThreeWayMerge(orig: Tunnel, latest: Tunnel) {
  const autoItems: AutoMergedField[] = []
  const conflicts: ConflictMergeItem[] = []
  let hasUnreadable = latest.secrets_set.length > 0

  suppressDirtyWatch = true
  try {
    for (const spec of buildMergeSpecs()) {
      if (spec.applicable && !spec.applicable()) continue
      const o = spec.fromTunnel(orig)
      const l = spec.fromTunnel(latest)
      const m = spec.fromForm()
      if (canonicalEq(o, l)) continue
      const fmt = spec.format ?? fmtScalar
      if (canonicalEq(o, m)) {
        spec.applyToForm(l)
        autoItems.push({ label: spec.label, from: fmt(o), to: fmt(l) })
      } else if (!canonicalEq(m, l)) {
        conflicts.push({
          key: spec.key,
          label: spec.label,
          latestDisplay: fmt(l),
          mineDisplay: fmt(m),
          choice: 'latest',
          applyChoice: (choice) => {
            if (choice === 'latest') {
              spec.applyToForm(l)
            }
          },
        })
      }
    }

    const secretSpecs: Array<{
      key: 'secret_key' | 'http_password' | 'lb_group_key' | 'plugin_password'
      label: string
      touched: () => boolean
      resetInput: () => void
    }> = [
      {
        key: 'secret_key',
        label: '访问密钥（secret_key）',
        touched: () => Boolean(form.secret_key.trim()),
        resetInput: () => {
          form.secret_key = ''
        },
      },
      {
        key: 'http_password',
        label: 'HTTP 认证密码（http_password）',
        touched: () => form.clear_http_password || Boolean(form.http_password.trim()),
        resetInput: () => {
          form.http_password = ''
          form.clear_http_password = false
        },
      },
      {
        key: 'lb_group_key',
        label: '负载均衡组密钥（lb_group_key）',
        touched: () => form.clear_lb_group_key || Boolean(form.lb_group_key.trim()),
        resetInput: () => {
          form.lb_group_key = ''
          form.clear_lb_group_key = false
        },
      },
      {
        key: 'plugin_password',
        label: '插件口令（plugin_password）',
        touched: () => form.clear_plugin_password || Boolean(form.plugin_password.trim()),
        resetInput: () => {
          form.plugin_password = ''
          form.clear_plugin_password = false
        },
      },
    ]

    for (const s of secretSpecs) {
      const wasSet = orig.secrets_set?.includes(s.key) ?? false
      const nowSet = latest.secrets_set?.includes(s.key) ?? false
      if (wasSet === nowSet) continue
      if (!s.touched()) {
        autoItems.push({
          label: s.label,
          from: wasSet ? '已设置' : '未设置',
          to: nowSet ? '已设置（已被修改）' : '已清除（已被修改）',
        })
      } else {
        conflicts.push({
          key: `secret:${s.key}`,
          label: s.label,
          latestDisplay: nowSet ? '已被修改为已设置状态' : '已被修改为已清除状态',
          mineDisplay: '保留我的密码输入 / 清除操作',
          choice: 'latest',
          applyChoice: (choice) => {
            if (choice === 'latest') s.resetInput()
          },
        })
      }
    }

    const headerGroups: Array<{
      field: 'request_headers' | 'response_headers' | 'plugin_request_headers'
      label: string
      stateRef: typeof requestHeadersState
    }> = [
      { field: 'request_headers', label: '自定义请求头', stateRef: requestHeadersState },
      { field: 'response_headers', label: '自定义响应头', stateRef: responseHeadersState },
      { field: 'plugin_request_headers', label: '插件请求头', stateRef: pluginHeadersState },
    ]

    for (const hg of headerGroups) {
      const initNames = orig.header_names?.[hg.field] ?? []
      const latestNames = latest.header_names?.[hg.field] ?? []
      if (latestNames.length > 0) hasUnreadable = true
      const initMap = new Map(initNames.map((n) => [n.toLowerCase(), n]))
      const latestMap = new Map(latestNames.map((n) => [n.toLowerCase(), n]))

      // 对方新增的头
      for (const [lower, latestName] of latestMap) {
        if (initMap.has(lower)) continue
        const addedMatch = hg.stateRef.value.added.find((p) => p.key.trim().toLowerCase() === lower)
        if (!addedMatch) {
          hg.stateRef.value.existing[latestName] = { action: 'keep', value: '', allowEmpty: false }
          autoItems.push({
            label: `${hg.label}「${latestName}」`,
            from: '未设置',
            to: '对方已新增（已被修改）',
          })
        } else {
          conflicts.push({
            key: `hdr:${hg.field}:${latestName}`,
            label: `${hg.label}「${latestName}」`,
            latestDisplay: '对方已新增（已被修改，不显示值）',
            mineDisplay: '使用我新增的值',
            choice: 'latest',
            applyChoice: (choice) => {
              hg.stateRef.value.added = hg.stateRef.value.added.filter(
                (p) => p.key.trim().toLowerCase() !== lower,
              )
              if (choice === 'latest') {
                hg.stateRef.value.existing[latestName] = {
                  action: 'keep',
                  value: '',
                  allowEmpty: false,
                }
              } else {
                hg.stateRef.value.existing[latestName] = {
                  action: 'override',
                  value: addedMatch.value,
                  allowEmpty: addedMatch.allowEmpty,
                }
              }
            },
          })
        }
      }

      // 对方删除的头
      for (const [lower, initName] of initMap) {
        if (latestMap.has(lower)) continue
        const existingEntry = hg.stateRef.value.existing[initName]
        if (!existingEntry || existingEntry.action !== 'override') {
          delete hg.stateRef.value.existing[initName]
          autoItems.push({
            label: `${hg.label}「${initName}」`,
            from: '已设置',
            to: '对方已删除',
          })
        } else {
          const captured = { ...existingEntry }
          conflicts.push({
            key: `hdr:${hg.field}:${initName}`,
            label: `${hg.label}「${initName}」`,
            latestDisplay: '对方已删除（已被修改）',
            mineDisplay: '按我的输入重新设置该请求头',
            choice: 'latest',
            applyChoice: (choice) => {
              delete hg.stateRef.value.existing[initName]
              if (choice === 'mine') {
                hg.stateRef.value.added.push({
                  key: initName,
                  value: captured.value,
                  allowEmpty: captured.allowEmpty,
                })
              }
            },
          })
        }
      }
    }
  } finally {
    suppressDirtyWatch = false
  }

  latestFetchedTunnel.value = latest
  autoMergedFields.value = autoItems
  mergeConflicts.value = conflicts
  staleHasUnreadableNotice.value = hasUnreadable
  staleResolutionPending.value = true
}

async function fetchLatestAndMerge(autoTriggered = false) {
  const id = activeBaseline.value?.id
  if (!id || reloadingLatest.value) return
  if (!autoTriggered && busy.value) return
  const orig = activeBaseline.value
  if (!orig) return
  reloadingLatest.value = true
  staleFetchError.value = null
  try {
    const fresh = await unwrap(api.GET('/tunnels/{id}', { params: { path: { id } } }))
    emit('reloaded', fresh)
    void loadGroupPeers(fresh)
    runThreeWayMerge(orig, fresh)
  } catch (err) {
    staleFetchError.value = err
  } finally {
    reloadingLatest.value = false
  }
}

function confirmMergeResolution() {
  const latest = latestFetchedTunnel.value
  if (!latest) return
  suppressDirtyWatch = true
  try {
    for (const item of mergeConflicts.value) {
      item.applyChoice(item.choice)
    }
    baselineTunnel.value = latest
    latestFetchedTunnel.value = null
    staleObjectError.value = false
    staleFetchError.value = null
    staleResolutionPending.value = false
    submitError.value = null
    checkResult.value = null
    lbGroupMismatchPeers.value = []
    autoMergedFields.value = []
    mergeConflicts.value = []
    reloadedNotice.value = '已合并最新版本（您的修改已保留，未改字段已采用最新值），请核对后点击「保存修改」。'
  } finally {
    suppressDirtyWatch = false
  }
}

function resetAllToLatest() {
  const latest = latestFetchedTunnel.value
  if (!latest) return
  suppressDirtyWatch = true
  try {
    baselineTunnel.value = latest
    applyEditingValues(latest)
    latestFetchedTunnel.value = null
    staleObjectError.value = false
    staleFetchError.value = null
    staleResolutionPending.value = false
    submitError.value = null
    checkResult.value = null
    lbGroupMismatchPeers.value = []
    autoMergedFields.value = []
    mergeConflicts.value = []
    reloadedNotice.value = '已放弃本地修改并加载服务器最新配置。'
  } finally {
    suppressDirtyWatch = false
  }
}

function buildEditPatchBody(
  base: Tunnel,
  secrets: TunnelSecrets | undefined,
  applyToGroup: boolean,
): { patch: Schemas['TunnelPatch']; hasContentChanges: boolean } {
  const patch: Partial<Schemas['TunnelPatch']> = {}
  const nextName = form.name.trim()
  if (nextName !== (base.name ?? '')) patch.name = nextName
  if (form.enabled !== base.enabled) patch.enabled = form.enabled

  const nextLocalIp = effectiveUsePlugin.value ? '' : form.local_ip.trim() || '127.0.0.1'
  if (nextLocalIp !== (base.local_ip ?? '')) patch.local_ip = nextLocalIp

  const nextLocalPort = effectiveUsePlugin.value ? null : form.local_port
  if (nextLocalPort !== (base.local_port ?? null)) patch.local_port = nextLocalPort

  if (typeMeta.value.supportsRemotePort) {
    if ((form.remote_port ?? null) !== (base.remote_port ?? null)) {
      patch.remote_port = form.remote_port
    }
  }
  if (typeMeta.value.supportsDomain) {
    const nextDomains = normalizedDomainList(form.custom_domains)
    const baseDomains = normalizedDomainList(base.custom_domains ?? [])
    if (!sameStringArray(nextDomains, baseDomains)) {
      patch.custom_domains = nextDomains
    }
    const nextSub = form.subdomain.trim().toLowerCase() || null
    const baseSub = base.subdomain ? base.subdomain.trim().toLowerCase() : null
    if (nextSub !== baseSub) {
      patch.subdomain = nextSub
    }
  }
  if (typeMeta.value.supportsLbGroup) {
    const nextGroup = form.lb_group.trim()
    const baseGroup = (base.lb_group ?? '').trim()
    if (nextGroup !== baseGroup) patch.lb_group = nextGroup
  }
  const nextRemark = form.remark.trim()
  if (nextRemark !== (base.remark ?? '').trim()) patch.remark = nextRemark

  const nextOptions = buildOptions()
  if (!canonicalEq(canonicalTunnelOptions(nextOptions), canonicalTunnelOptions(base.options))) {
    patch.options = nextOptions
  }
  if (secrets) patch.secrets = secrets

  const hasContentChanges = Object.keys(patch).length > 0
  if (applyToGroup) patch.apply_to_group = true
  patch.expected_updated_at = base.updated_at
  return { patch: patch as Schemas['TunnelPatch'], hasContentChanges }
}

async function runConflictCheck(): Promise<TunnelCheckResult | null> {
  if (busy.value) return null
  if (!form.frpc_id) {
    checkError.value = new Error('请先选择所属 frpc 连接')
    return null
  }
  const epoch = checkEpoch
  const body = buildCheckBody(false)
  checking.value = true
  checkError.value = null
  submitError.value = null
  lbGroupMismatchPeers.value = []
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

const crtKeyHalfFilled = computed(
  () =>
    effectiveUsePlugin.value &&
    isPluginFieldAllowed('crt_path') &&
    isPluginFieldAllowed('key_path') &&
    Boolean(form.plugin_crt_path.trim()) !== Boolean(form.plugin_key_path.trim()),
)

function validateBasicFields(): string | null {
  if (!isEdit.value && !form.frpc_id) return '请选择所属 frpc 连接'
  if (!form.name.trim()) return '请填写隧道名称'
  if (!effectiveUsePlugin.value) {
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
    if (crtKeyHalfFilled.value) {
      return '证书路径（crt_path）和私钥路径（key_path）必须同时填写，或同时留空使用 frp 自签名证书'
    }
    if (
      isPluginFieldAllowed('plugin_password') &&
      form.plugin_password.trim() &&
      !form.plugin_username.trim()
    ) {
      return '设置插件口令时必须填写插件用户名（username）'
    }
    if (isPluginFieldAllowed('plugin_request_headers')) {
      const pErr = validateHeaderEditorState(pluginHeadersState.value, '插件请求头')
      if (pErr) return pErr
    }
  }

  if (typeMeta.value.supportsDomain && form.custom_domains.length === 0 && !form.subdomain.trim()) {
    return `${form.type.toUpperCase()} 隧道需要至少填写自定义域名或子域名之一`
  }
  if (typeMeta.value.supportsHttpAuth && form.http_password.trim() && !form.http_user.trim()) {
    return '设置 HTTP 认证密码时必须填写 HTTP 用户名'
  }
  if (typeMeta.value.supportsHostRewrite) {
    const reqErr = validateHeaderEditorState(requestHeadersState.value, '自定义请求头')
    if (reqErr) return reqErr
    const respErr = validateHeaderEditorState(responseHeadersState.value, '自定义响应头')
    if (respErr) return respErr
  }
  if (!effectiveUsePlugin.value && form.health_check_type === 'http' && !form.health_check_path.trim()) {
    return '启用 HTTP 健康检查时请填写探测路径（path）'
  }
  if (form.bandwidth_limit.trim() && !/^\d+(\.\d+)?(KB|MB)$/.test(form.bandwidth_limit.trim())) {
    return '限速格式应为数字加 KB 或 MB，例如 1MB、512KB'
  }
  return null
}

function resolveGroupConfirm(ok: boolean) {
  groupConfirmOpen.value = false
  const resolve = groupConfirmResolve
  groupConfirmResolve = null
  if (resolve) resolve(ok)
}

function confirmGroupSync(peerLines: string[], changedLabels: string[], groupName: string): Promise<boolean> {
  if (groupConfirmResolve) {
    groupConfirmResolve(false)
    groupConfirmResolve = null
  }
  groupConfirmTitle.value = `确认同步修改负载均衡组「${groupName}」？`
  groupConfirmFieldsText.value = changedLabels.length > 0 ? changedLabels.join('、') : '组共享字段'
  groupConfirmPeers.value = peerLines
  groupConfirmOpen.value = true
  return new Promise((resolve) => {
    groupConfirmResolve = resolve
  })
}

async function handleSubmit(forceApplyToGroup = false) {
  if (busy.value || staleResolutionPending.value) return
  submitError.value = null
  checkError.value = null
  staleObjectError.value = false
  staleFetchError.value = null
  reloadedNotice.value = null
  lbGroupMismatchPeers.value = []

  const invalidMsg = validateBasicFields()
  if (invalidMsg) {
    submitError.value = new Error(invalidMsg)
    return
  }

  // 在锁定前捕获表单快照与校验周期，避免检查期间数据漂移
  const epoch = checkEpoch
  const editTarget = activeBaseline.value
  const sameGroupStaying = isStayingInExistingGroup.value
  const changedShared = [...changedSharedFields.value]
  const peersSnapshot = [...groupPeers.value]
  const initialApplyToGroup = forceApplyToGroup && sameGroupStaying

  const secrets = buildSecrets()
  let patchSnapshot: Schemas['TunnelPatch'] | null = null
  if (isEdit.value && editTarget) {
    const built = buildEditPatchBody(editTarget, secrets, initialApplyToGroup)
    if (!built.hasContentChanges) {
      message.info('未修改任何配置')
      emit('update:show', false)
      return
    }
    patchSnapshot = built.patch
  }

  const createCommon: Schemas['TunnelFields'] = {
    name: form.name.trim(),
    enabled: form.enabled,
    local_ip: effectiveUsePlugin.value ? '' : form.local_ip.trim() || '127.0.0.1',
    local_port: effectiveUsePlugin.value ? null : form.local_port,
    remark: form.remark.trim(),
    options: buildOptions(),
  }
  if (typeMeta.value.supportsRemotePort) {
    createCommon.remote_port = form.remote_port
  }
  if (typeMeta.value.supportsDomain) {
    createCommon.custom_domains = form.custom_domains.map((d) => d.trim()).filter(Boolean)
    createCommon.subdomain = form.subdomain.trim() || null
  }
  if (typeMeta.value.supportsLbGroup) {
    createCommon.lb_group = form.lb_group.trim()
  }
  const createFrpcId = form.frpc_id
  const createType = form.type

  saving.value = true
  try {
    let applyToGroup = initialApplyToGroup
    let checkApiAvailable = true

    // 先不带 apply_to_group 检查（除非本次已由用户确认整组重试）
    let checked: TunnelCheckResult | null = null
    try {
      checked = await unwrap(
        api.POST('/tunnels/check', {
          body: buildCheckBody(applyToGroup),
        }),
      )
    } catch (err) {
      if (isNotImplemented(err)) {
        checkApiAvailable = false
      } else {
        if (props.show && epoch === checkEpoch) {
          checkError.value = err
        }
        return
      }
    }

    if (!props.show || epoch !== checkEpoch) return

    if (checked && !checked.ok) {
      const mismatchItems = checked.conflicts.filter((c) => c.code === 'lb_group_mismatch')
      const otherItems = checked.conflicts.filter((c) => c.code !== 'lb_group_mismatch')

      if (otherItems.length > 0 || !sameGroupStaying || mismatchItems.length === 0 || applyToGroup) {
        checkResult.value = checked
        submitError.value = new Error('保存前冲突检查未通过，请根据下方提示修正后再保存')
        return
      }

      const peerMap = new Map<string, { id: string; name?: string; message: string }>()
      for (const c of mismatchItems) {
        const pid = c.tunnel_id || c.field
        if (pid) {
          peerMap.set(pid, {
            id: pid,
            name: peersSnapshot.find((p) => p.id === pid)?.name,
            message: c.message,
          })
        }
      }
      for (const p of peersSnapshot) {
        if (!peerMap.has(p.id)) {
          peerMap.set(p.id, { id: p.id, name: p.name, message: '同组共享字段将同步更新' })
        }
      }
      const mismatchList = [...peerMap.values()]
      const ok = await confirmGroupSync(
        mismatchList.map((m) => formatPeerDisplay(m.id)),
        changedShared,
        editTarget?.lb_group ?? '',
      )
      if (!props.show || epoch !== checkEpoch) return
      if (!ok) {
        checkResult.value = checked
        lbGroupMismatchPeers.value = mismatchList
        submitError.value = new Error('当前修改会造成同组配置不一致（lb_group_mismatch），已取消保存')
        return
      }

      applyToGroup = true
      try {
        const rechecked = await unwrap(
          api.POST('/tunnels/check', {
            body: buildCheckBody(true),
          }),
        )
        if (!props.show || epoch !== checkEpoch) return
        checkResult.value = rechecked
        if (!rechecked.ok) {
          submitError.value = new Error('整组冲突检查未通过，请根据下方提示修正后再保存')
          return
        }
      } catch (err) {
        if (!isNotImplemented(err)) {
          if (props.show && epoch === checkEpoch) {
            checkError.value = err
          }
          return
        }
      }
    } else {
      if (checked) {
        checkResult.value = checked
      }
      // 当检查未发现冲突（如仅改密码/请求头，或 501），但本地确认存在同组隧道且改了共享字段时也先征求确认
      if (!applyToGroup && sameGroupStaying && changedShared.length > 0 && peersSnapshot.length > 0) {
        const ok = await confirmGroupSync(
          peersSnapshot.map((p) => formatPeerDisplay(p.id)),
          changedShared,
          editTarget?.lb_group ?? '',
        )
        if (!props.show || epoch !== checkEpoch) return
        if (!ok) {
          submitError.value = new Error('已取消保存：修改组内共享字段需确认是否同步整组')
          return
        }
        applyToGroup = true
        if (checkApiAvailable && checked) {
          try {
            const rechecked = await unwrap(
              api.POST('/tunnels/check', {
                body: buildCheckBody(true),
              }),
            )
            if (!props.show || epoch !== checkEpoch) return
            checkResult.value = rechecked
            if (!rechecked.ok) {
              submitError.value = new Error('整组冲突检查未通过，请根据下方提示修正后再保存')
              return
            }
          } catch (err) {
            if (!isNotImplemented(err)) {
              if (props.show && epoch === checkEpoch) {
                checkError.value = err
              }
              return
            }
          }
        }
      }
    }

    let saved: Tunnel
    if (isEdit.value && editTarget && patchSnapshot) {
      const body: Schemas['TunnelPatch'] = { ...patchSnapshot }
      if (applyToGroup) body.apply_to_group = true
      saved = await unwrap(
        api.PATCH('/tunnels/{id}', {
          params: { path: { id: editTarget.id } },
          body,
        }),
      )
      emit('saved', saved, false)
    } else {
      const body: Schemas['TunnelCreate'] = {
        ...createCommon,
        frpc_id: createFrpcId,
        name: createCommon.name ?? '',
        type: createType,
      }
      if (secrets) body.secrets = secrets
      saved = await unwrap(api.POST('/tunnels', { body }))
      emit('saved', saved, true)
    }
    emit('update:show', false)
  } catch (err) {
    if (err instanceof ApiError && err.code === 'stale_object') {
      staleObjectError.value = true
      submitError.value = err
      void fetchLatestAndMerge(true)
      return
    }
    if (err instanceof ApiError && err.code === 'lb_group_mismatch') {
      lbGroupMismatchPeers.value = err.fields.map((f) => ({
        id: f.field,
        name: peersSnapshot.find((p) => p.id === f.field)?.name,
        message: f.message,
      }))
      submitError.value = err
      return
    }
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
        {{ willAutoClearItems.join('、') }}。如不希望清除，请恢复对应设置或重新输入新值。
      </NAlert>

      <NAlert
        v-if="isStayingInExistingGroup && changedSharedFields.length > 0 && groupPeers.length > 0"
        type="info"
        :title="`已修改负载均衡组「${activeBaseline?.lb_group}」的共享字段（共影响 ${groupPeers.length} 条同组隧道）`"
      >
        <div class="conflict-wrap">
          <span>涉及共享字段：{{ changedSharedFields.join('、') }}。保存时将确认是否同步更新以下同组隧道：</span>
          <ul class="conflict-list">
            <li v-for="peer in groupPeers" :key="peer.id">
              {{ peer.name }}（连接：{{ peer.frpc_name }} · <span class="mono">{{ peer.id }}</span>）
            </li>
          </ul>
        </div>
      </NAlert>

      <NAlert
        v-if="staleObjectError"
        type="warning"
        title="隧道在打开编辑后已被其他操作修改（stale_object）"
      >
        <div class="conflict-wrap">
          <span v-if="reloadingLatest">正在读取服务器最新版本并与当前输入进行三方比较…</span>
          <template v-else-if="staleFetchError">
            <span>读取最新隧道版本失败，您的当前输入已全部保留：</span>
            <ErrorAlert :error="staleFetchError" retryable @retry="fetchLatestAndMerge(false)" />
          </template>
          <template v-else-if="staleResolutionPending">
            <span>已按「打开表单时的值 / 对方最新值 / 我的输入」完成三方比较：</span>
            <div v-if="autoMergedFields.length > 0" class="merge-section">
              <strong>您未修改以下字段，已自动采用他人最新值：</strong>
              <ul class="conflict-list">
                <li v-for="(item, idx) in autoMergedFields" :key="idx">
                  {{ item.label }}：<span class="mono">{{ item.from }}</span> → <span class="mono">{{ item.to }}</span>
                </li>
              </ul>
            </div>
            <div v-else class="merge-section">
              <span>他人未修改您未编辑的普通字段。</span>
            </div>

            <div v-if="mergeConflicts.length > 0" class="merge-section">
              <strong>以下字段双方均已修改，请逐项选择保留哪一方（默认采用最新值）：</strong>
              <div v-for="c in mergeConflicts" :key="c.key" class="merge-conflict-row">
                <span class="merge-conflict-label">{{ c.label }}</span>
                <NRadioGroup v-model:value="c.choice" size="small">
                  <NSpace vertical>
                    <NRadio value="latest">采用最新值（默认）：{{ c.latestDisplay }}</NRadio>
                    <NRadio value="mine">保留我的输入：{{ c.mineDisplay }}</NRadio>
                  </NSpace>
                </NRadioGroup>
              </div>
            </div>

            <span v-if="staleHasUnreadableNotice" class="merge-hint">
              说明：口令、头的值与组密钥内容只写不读；若对方仅替换了原有名称的值，未冲突项将保留最新设置。
            </span>

            <NSpace>
              <NButton
                size="small"
                type="primary"
                @click="confirmMergeResolution"
              >
                确认以上合并结果
              </NButton>
              <NButton
                size="small"
                secondary
                @click="resetAllToLatest"
              >
                放弃我的修改并采用最新配置
              </NButton>
            </NSpace>
          </template>
        </div>
      </NAlert>

      <NAlert v-if="reloadedNotice" type="success" :title="reloadedNotice" />

      <NAlert
        v-if="lbGroupMismatchPeers.length > 0"
        type="error"
        title="与负载均衡组内其他隧道配置不一致（lb_group_mismatch）"
      >
        <div class="conflict-wrap">
          <span>当前修改了同组共享字段，若仅更新本隧道会破坏同组一致性。受影响的同组隧道如下：</span>
          <ul class="conflict-list">
            <li v-for="peer in lbGroupMismatchPeers" :key="peer.id">
              <span class="mono">{{ peer.name || peer.id }}</span>（{{ peer.id }}）：{{ peer.message }}
            </li>
          </ul>
          <div v-if="isStayingInExistingGroup">
            <NButton
              size="small"
              type="primary"
              :loading="saving"
              :disabled="busy"
              @click="handleSubmit(true)"
            >
              确认同步修改同组全部隧道并保存
            </NButton>
          </div>
        </div>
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
              <template v-if="c.tunnel_id">
                — 受影响隧道：<span class="mono">{{ formatPeerDisplay(c.tunnel_id) }}</span>
              </template>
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

      <NForm label-placement="top" :disabled="busy || staleResolutionPending" @submit.prevent="handleSubmit(false)">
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

        <!-- 本地目标或插件开关（UDP / SUDP 不支持客户端插件） -->
        <NFormItem v-if="typeMeta.supportsPlugin" label="本地服务映射方式">
          <div class="switch-row">
            <NSwitch v-model:value="form.use_plugin" :disabled="busy" />
            <span class="switch-label">
              {{ form.use_plugin ? '使用 frpc 客户端插件（无需填写本地 IP 和端口）' : '映射本地 IP 与端口' }}
            </span>
          </div>
        </NFormItem>
        <NAlert v-else type="info" class="mb-alert">
          {{ form.type.toUpperCase() }} 隧道不支持客户端插件，需填写本地监听地址与端口。
        </NAlert>

        <div v-if="!effectiveUsePlugin" class="form-row-2">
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
            <NFormItem
              v-if="isPluginFieldAllowed('username')"
              label="插件用户名（username）"
              :required="isPluginFieldAllowed('plugin_password') && Boolean(form.plugin_password.trim())"
              :feedback="
                isEdit &&
                samePluginAsOriginal &&
                hasSecretSet('plugin_password') &&
                Boolean(activeBaseline?.options?.plugin?.username) &&
                !form.plugin_username.trim()
                  ? '已清空用户名，保存时将同步清除已设置的插件口令'
                  : undefined
              "
            >
              <NInput v-model:value="form.plugin_username" placeholder="设置口令时必填" />
            </NFormItem>
            <NFormItem v-if="isPluginFieldAllowed('plugin_password')" label="插件口令（secrets.plugin_password）">
              <div class="secret-col">
                <NInput
                  v-model:value="form.plugin_password"
                  type="password"
                  show-password-on="click"
                  :disabled="busy || form.clear_plugin_password"
                  :placeholder="
                    canKeepExistingPluginPassword
                      ? '已设置（留空保持不变）'
                      : isEdit && hasSecretSet('plugin_password')
                        ? samePluginAsOriginal
                          ? '用户名已清空，保存时将自动清除原口令'
                          : '更换插件后原口令已失效，如需请重新输入'
                        : '可选（需同时填写用户名）'
                  "
                />
                <NCheckbox
                  v-if="canKeepExistingPluginPassword"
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
              :validation-status="crtKeyHalfFilled ? 'error' : undefined"
              :feedback="
                crtKeyHalfFilled
                  ? '证书与私钥必须同时填写，或同时留空'
                  : '可选；与私钥同时留空时使用 frp 自签名证书'
              "
            >
              <NInput v-model:value="form.plugin_crt_path" placeholder="可选，如 /etc/certs/server.crt" />
            </NFormItem>
            <NFormItem
              v-if="isPluginFieldAllowed('key_path')"
              label="设备端私钥路径（key_path）"
              :validation-status="crtKeyHalfFilled ? 'error' : undefined"
              :feedback="
                crtKeyHalfFilled
                  ? '证书与私钥必须同时填写，或同时留空'
                  : '可选；与证书同时留空时使用 frp 自签名证书'
              "
            >
              <NInput v-model:value="form.plugin_key_path" placeholder="可选，如 /etc/certs/server.key" />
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
              :hint="
                pluginHeadersWereCleared
                  ? '已更换插件类型：原插件请求头将在保存时自动清除，可点击“重设新值”或添加新头'
                  : '仅写不读：已设置的头值不可回显，可覆盖新值或标记删除'
              "
              :state="pluginHeadersState"
              :existing-cleared="pluginHeadersWereCleared"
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
            <NFormItem
              label="HTTP 基本认证用户"
              :required="Boolean(form.http_password.trim())"
              :feedback="
                isEdit &&
                hasSecretSet('http_password') &&
                Boolean(activeBaseline?.options?.http_user) &&
                !form.http_user.trim()
                  ? '已清空用户名，保存时将同步清除原 HTTP 认证密码'
                  : undefined
              "
            >
              <NInput v-model:value="form.http_user" placeholder="设置密码时必填" />
            </NFormItem>
            <NFormItem label="HTTP 基本认证密码">
              <div class="secret-col">
                <NInput
                  v-model:value="form.http_password"
                  type="password"
                  show-password-on="click"
                  :disabled="busy || form.clear_http_password"
                  :placeholder="
                    canKeepExistingHttpPassword
                      ? '已设置（留空保持不变）'
                      : isEdit && hasSecretSet('http_password') && Boolean(activeBaseline?.options?.http_user) && !form.http_user.trim()
                        ? '用户名已清空，保存时将自动清除原密码'
                        : '可选（需同时填写用户名）'
                  "
                />
                <NCheckbox
                  v-if="canKeepExistingHttpPassword"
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
                :placeholder="
                  canKeepExistingLbGroupKey
                    ? '已设置（留空保持不变）'
                    : isEdit && hasSecretSet('lb_group_key')
                      ? '更换分组后原密钥已失效，如需请重新输入'
                      : '同组需一致'
                "
              />
              <NCheckbox
                v-if="canKeepExistingLbGroupKey"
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

        <!-- 高级选项默认收起，使用真实按钮支持键盘聚焦和回车/空格展开 -->
        <div class="advanced-section">
          <NButton
            secondary
            block
            class="collapse-toggle-btn"
            :aria-expanded="advancedExpanded"
            aria-controls="tunnel-advanced-panel"
            @click="advancedExpanded = !advancedExpanded"
          >
            <template #icon>
              <NIcon :component="advancedExpanded ? ChevronDown : ChevronRight" />
            </template>
            高级选项（加密、压缩、限速、健康检查、请求头）
          </NButton>
          <div v-show="advancedExpanded" id="tunnel-advanced-panel" class="advanced-panel">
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

            <template v-if="!effectiveUsePlugin">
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
            </template>
            <NAlert v-else type="info" class="mb-alert">
              使用客户端插件时不支持健康检查（frp 不会对插件代理执行探测）。
            </NAlert>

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
          </div>
        </div>
      </NForm>
    </div>

    <template #footer>
      <div class="modal-footer-bar">
        <NButton
          secondary
          :loading="checking"
          :disabled="busy || staleResolutionPending || !form.frpc_id"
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
            :disabled="busy || staleResolutionPending || (!isEdit && effectiveFrpcList.length === 0)"
            @click="handleSubmit(false)"
          >
            {{ isEdit ? '保存修改' : '创建隧道' }}
          </NButton>
        </NSpace>
      </div>
    </template>
  </NModal>

  <NModal
    :show="groupConfirmOpen"
    preset="card"
    :title="groupConfirmTitle"
    :mask-closable="false"
    style="width: min(520px, calc(100vw - 24px))"
    @update:show="(v) => !v && resolveGroupConfirm(false)"
  >
    <div class="conflict-wrap">
      <span>本次修改涉及共享字段（{{ groupConfirmFieldsText }}）。为保持组内配置一致，以下 {{ groupConfirmPeers.length }} 条同组隧道将一并更新：</span>
      <ul class="conflict-list">
        <li v-for="(peerLine, idx) in groupConfirmPeers" :key="idx">
          {{ peerLine }}
        </li>
      </ul>
      <span class="merge-hint">确认后将带上 apply_to_group 同步修改整组，任一隧道冲突则全部回滚。</span>
    </div>
    <template #footer>
      <NSpace justify="end">
        <NButton @click="resolveGroupConfirm(false)">取消</NButton>
        <NButton type="primary" @click="resolveGroupConfirm(true)">确认整组同步并保存</NButton>
      </NSpace>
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

.advanced-section {
  margin-top: 4px;
}

.collapse-toggle-btn {
  justify-content: flex-start;
}

.advanced-panel {
  margin-top: 10px;
  padding-top: 8px;
  border-top: 1px solid var(--zfrp-border);
}

.merge-section {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.merge-conflict-row {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 8px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface);
}

.merge-conflict-label {
  font-weight: 600;
  font-size: 13px;
}

.merge-hint {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.modal-footer-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
</style>
