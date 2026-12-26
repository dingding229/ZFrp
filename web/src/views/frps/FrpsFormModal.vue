<script setup lang="ts">
import { AlertTriangle, ChevronDown, ChevronRight, Plus, Trash2 } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NInputNumber,
  NModal,
  NSelect,
  NSpace,
  useMessage,
  type SelectOption,
} from 'naive-ui'
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { api, ApiError, getFieldErrors, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert } from '@/components'
import { useConfirm } from '@/composables/useConfirm'

type Frps = Schemas['Frps']
type NodeItem = Schemas['Node']
type PortRange = Schemas['PortRange']
type FrpsOptions = Schemas['FrpsOptions']

const props = defineProps<{
  show: boolean
  editing: Frps | null
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  saved: [frps: Frps, created: boolean, restarted?: boolean]
}>()

const router = useRouter()
const message = useMessage()
const confirm = useConfirm()

const saving = ref(false)
const advancedExpanded = ref(false)
const initialOptionsSnapshot = ref('')
const submitError = ref<unknown>(null)
const affectedTargets = ref<
  Array<{ id: string; kind: 'tunnel' | 'visitor' | 'frpc' | 'unknown'; name: string; message: string }>
>([])
const isEntityConflict = computed(
  () =>
    submitError.value instanceof ApiError &&
    (submitError.value.code === 'tunnels_affected' || submitError.value.code === 'clients_affected'),
)
const fieldErrors = computed(() => (isEntityConflict.value ? {} : getFieldErrors(submitError.value)))
const allEligibleNodes = ref<NodeItem[]>([])
const nodesLoading = ref(false)
const nodesError = ref<unknown>(null)
let nodesSeq = 0

const form = reactive({
  node_id: '' as string,
  name: '',
  public_host: '',
  bind_addr: '0.0.0.0',
  bind_port: 7000 as number | null,
  auth_token: '',
  frp_version: '',
  subdomain_host: '',
  kcp_bind_port: null as number | null,
  quic_bind_port: null as number | null,
  vhost_http_port: null as number | null,
  vhost_https_port: null as number | null,
  tcpmux_connect_port: null as number | null,
  allow_ports: [] as PortRange[],
  // options
  proxy_bind_addr: '',
  vhost_http_timeout: null as number | null,
  tcpmux_passthrough: null as boolean | null,
  max_ports_per_client: null as number | null,
  user_conn_timeout: null as number | null,
  udp_packet_size: null as number | null,
  detailed_errors_to_client: null as boolean | null,
  tcp_mux: null as boolean | null,
  max_pool_count: null as number | null,
  heartbeat_timeout: null as number | null,
  tls_force: null as boolean | null,
  log_level: null as NonNullable<FrpsOptions['log_level']> | null,
  log_max_days: null as number | null,
})

const isEdit = computed(() => props.editing !== null)

const eligibleNodes = computed(() => allEligibleNodes.value)

async function fetchNodesByRole(role: 'frps' | 'hybrid'): Promise<NodeItem[]> {
  const list: NodeItem[] = []
  let page = 1
  while (true) {
    const res = await unwrap(
      api.GET('/nodes', { params: { query: { role, page, page_size: 100 } } }),
    )
    list.push(...res.items)
    if (list.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return list
}

async function loadEligibleNodes() {
  const seq = ++nodesSeq
  nodesLoading.value = true
  nodesError.value = null
  try {
    const [frpsNodes, hybridNodes] = await Promise.all([
      fetchNodesByRole('frps'),
      fetchNodesByRole('hybrid'),
    ])
    if (seq !== nodesSeq) return
    const merged = new Map<string, NodeItem>()
    for (const n of [...frpsNodes, ...hybridNodes]) merged.set(n.id, n)
    allEligibleNodes.value = [...merged.values()]
    if (!isEdit.value) {
      if (!form.node_id || !allEligibleNodes.value.some((n) => n.id === form.node_id)) {
        form.node_id = allEligibleNodes.value[0]?.id ?? ''
      }
    }
  } catch (err) {
    if (seq !== nodesSeq) return
    nodesError.value = err
  } finally {
    if (seq === nodesSeq) nodesLoading.value = false
  }
}

const nodeOptions = computed<SelectOption[]>(() =>
  eligibleNodes.value.map((n) => ({
    label: `${n.name}（${n.role} · ${n.online ? '在线' : '离线'}）`,
    value: n.id,
  })),
)

const logLevelOptions: SelectOption[] = [
  { label: '默认（由系统决定）', value: '' },
  { label: 'trace', value: 'trace' },
  { label: 'debug', value: 'debug' },
  { label: 'info', value: 'info' },
  { label: 'warn', value: 'warn' },
  { label: 'error', value: 'error' },
]

const triStateBoolOptions: SelectOption[] = [
  { label: '默认（使用 frp 默认值）', value: 'default' },
  { label: '开启（true）', value: 'true' },
  { label: '关闭（false）', value: 'false' },
]

function boolToSelect(val: boolean | null): string {
  if (val === true) return 'true'
  if (val === false) return 'false'
  return 'default'
}

function selectToBool(val: string): boolean | null {
  if (val === 'true') return true
  if (val === 'false') return false
  return null
}

function resetForm() {
  submitError.value = null
  affectedTargets.value = []
  advancedExpanded.value = false
  if (props.editing) {
    const e = props.editing
    form.node_id = e.node_id
    form.name = e.name ?? ''
    form.public_host = e.public_host ?? ''
    form.bind_addr = e.bind_addr || '0.0.0.0'
    form.bind_port = e.bind_port ?? 7000
    form.auth_token = ''
    form.frp_version = ''
    form.subdomain_host = e.subdomain_host || ''
    form.kcp_bind_port = e.kcp_bind_port ?? null
    form.quic_bind_port = e.quic_bind_port ?? null
    form.vhost_http_port = e.vhost_http_port ?? null
    form.vhost_https_port = e.vhost_https_port ?? null
    form.tcpmux_connect_port = e.tcpmux_connect_port ?? null
    form.allow_ports = (e.allow_ports ?? []).map((p) => ({ start: p.start, end: p.end }))
    const opts = e.options ?? {}
    form.proxy_bind_addr = opts.proxy_bind_addr ?? ''
    form.vhost_http_timeout = opts.vhost_http_timeout ?? null
    form.tcpmux_passthrough = opts.tcpmux_passthrough ?? null
    form.max_ports_per_client = opts.max_ports_per_client ?? null
    form.user_conn_timeout = opts.user_conn_timeout ?? null
    form.udp_packet_size = opts.udp_packet_size ?? null
    form.detailed_errors_to_client = opts.detailed_errors_to_client ?? null
    form.tcp_mux = opts.transport?.tcp_mux ?? null
    form.max_pool_count = opts.transport?.max_pool_count ?? null
    form.heartbeat_timeout = opts.transport?.heartbeat_timeout ?? null
    form.tls_force = opts.transport?.tls_force ?? null
    form.log_level = opts.log_level ?? null
    form.log_max_days = opts.log_max_days ?? null
    initialOptionsSnapshot.value = JSON.stringify(buildOptions())
  } else {
    form.node_id = ''
    form.name = ''
    form.public_host = ''
    form.bind_addr = '0.0.0.0'
    form.bind_port = 7000
    form.auth_token = ''
    form.frp_version = ''
    form.subdomain_host = ''
    form.kcp_bind_port = null
    form.quic_bind_port = null
    form.vhost_http_port = null
    form.vhost_https_port = null
    form.tcpmux_connect_port = null
    form.allow_ports = []
    form.proxy_bind_addr = ''
    form.vhost_http_timeout = null
    form.tcpmux_passthrough = null
    form.max_ports_per_client = null
    form.user_conn_timeout = null
    form.udp_packet_size = null
    form.detailed_errors_to_client = null
    form.tcp_mux = null
    form.max_pool_count = null
    form.heartbeat_timeout = null
    form.tls_force = null
    form.log_level = null
    form.log_max_days = null
    initialOptionsSnapshot.value = ''
  }
}

watch(
  () => props.show,
  (open) => {
    if (open) {
      resetForm()
      if (!isEdit.value) {
        void loadEligibleNodes()
      }
    } else {
      form.auth_token = ''
      submitError.value = null
      affectedTargets.value = []
    }
  },
  { immediate: true },
)

function addPortRange() {
  form.allow_ports.push({ start: 10000, end: 20000 })
}

function removePortRange(idx: number) {
  form.allow_ports.splice(idx, 1)
}

function buildOptions(): FrpsOptions {
  const opts: FrpsOptions = {}
  if (form.proxy_bind_addr.trim()) opts.proxy_bind_addr = form.proxy_bind_addr.trim()
  if (form.vhost_http_timeout !== null) opts.vhost_http_timeout = form.vhost_http_timeout
  if (form.tcpmux_passthrough !== null) opts.tcpmux_passthrough = form.tcpmux_passthrough
  if (form.max_ports_per_client !== null) opts.max_ports_per_client = form.max_ports_per_client
  if (form.user_conn_timeout !== null) opts.user_conn_timeout = form.user_conn_timeout
  if (form.udp_packet_size !== null) opts.udp_packet_size = form.udp_packet_size
  if (form.detailed_errors_to_client !== null) {
    opts.detailed_errors_to_client = form.detailed_errors_to_client
  }
  const transport: NonNullable<FrpsOptions['transport']> = {}
  if (form.tcp_mux !== null) transport.tcp_mux = form.tcp_mux
  if (form.max_pool_count !== null) transport.max_pool_count = form.max_pool_count
  if (form.heartbeat_timeout !== null) transport.heartbeat_timeout = form.heartbeat_timeout
  if (form.tls_force !== null) transport.tls_force = form.tls_force
  if (Object.keys(transport).length > 0) opts.transport = transport
  if (form.log_level) opts.log_level = form.log_level
  if (form.log_max_days !== null) opts.log_max_days = form.log_max_days
  return opts
}

function close() {
  if (saving.value) return
  form.auth_token = ''
  emit('update:show', false)
}

function buildPatchForEditing(e: Frps, commonFields: Schemas['FrpsFields']): {
  patch: Schemas['FrpsPatch']
  onlyNameChanged: boolean
  hasRestartChanges: boolean
} {
  const patch: Schemas['FrpsPatch'] = {}
  if (commonFields.name !== (e.name ?? '')) patch.name = commonFields.name
  if (commonFields.public_host !== (e.public_host ?? '')) {
    patch.public_host = commonFields.public_host
  }
  if (commonFields.bind_addr !== (e.bind_addr || '0.0.0.0')) {
    patch.bind_addr = commonFields.bind_addr
  }
  if (commonFields.bind_port !== (e.bind_port ?? 7000)) {
    patch.bind_port = commonFields.bind_port
  }
  if (commonFields.kcp_bind_port !== (e.kcp_bind_port ?? null)) {
    patch.kcp_bind_port = commonFields.kcp_bind_port
  }
  if (commonFields.quic_bind_port !== (e.quic_bind_port ?? null)) {
    patch.quic_bind_port = commonFields.quic_bind_port
  }
  if (commonFields.vhost_http_port !== (e.vhost_http_port ?? null)) {
    patch.vhost_http_port = commonFields.vhost_http_port
  }
  if (commonFields.vhost_https_port !== (e.vhost_https_port ?? null)) {
    patch.vhost_https_port = commonFields.vhost_https_port
  }
  if (commonFields.tcpmux_connect_port !== (e.tcpmux_connect_port ?? null)) {
    patch.tcpmux_connect_port = commonFields.tcpmux_connect_port
  }
  if (commonFields.subdomain_host !== (e.subdomain_host || '')) {
    patch.subdomain_host = commonFields.subdomain_host
  }
  const prevAllowPorts = (e.allow_ports ?? []).map((p) => ({ start: p.start, end: p.end }))
  if (JSON.stringify(commonFields.allow_ports) !== JSON.stringify(prevAllowPorts)) {
    patch.allow_ports = commonFields.allow_ports
  }
  if (JSON.stringify(commonFields.options) !== initialOptionsSnapshot.value) {
    patch.options = commonFields.options
  }
  const keys = Object.keys(patch)
  const onlyNameChanged = keys.length === 1 && patch.name !== undefined
  return { patch, onlyNameChanged, hasRestartChanges: keys.length > 0 && !onlyNameChanged }
}

const editPatchState = computed(() => {
  if (!props.editing) {
    return { onlyNameChanged: false, hasRestartChanges: false }
  }
  const e = props.editing
  const commonFields: Schemas['FrpsFields'] = {
    name: form.name.trim(),
    public_host: form.public_host.trim(),
    bind_addr: form.bind_addr.trim() || '0.0.0.0',
    bind_port: form.bind_port ?? 7000,
    kcp_bind_port: form.kcp_bind_port,
    quic_bind_port: form.quic_bind_port,
    vhost_http_port: form.vhost_http_port,
    vhost_https_port: form.vhost_https_port,
    tcpmux_connect_port: form.tcpmux_connect_port,
    subdomain_host: form.subdomain_host.trim(),
    allow_ports: form.allow_ports.map((p) => ({ start: p.start ?? 0, end: p.end ?? 0 })),
    options: buildOptions(),
  }
  return buildPatchForEditing(e, commonFields)
})

async function handleSubmit() {
  submitError.value = null

  if (!isEdit.value && !form.node_id) {
    submitError.value = new Error('请选择一个角色为 frps 或 hybrid 的节点')
    return
  }
  if (!form.name.trim()) {
    submitError.value = new Error('请填写服务端名称')
    return
  }
  if (!form.public_host.trim()) {
    submitError.value = new Error('请填写公网地址（public_host），供 frpc 与访问者连接')
    return
  }
  if (!form.bind_port) {
    submitError.value = new Error('请填写主监听端口（bind_port）')
    return
  }

  for (let i = 0; i < form.allow_ports.length; i += 1) {
    const r = form.allow_ports[i]!
    if (
      r.start === null ||
      r.start === undefined ||
      r.end === null ||
      r.end === undefined ||
      !Number.isInteger(r.start) ||
      !Number.isInteger(r.end) ||
      r.start < 1 ||
      r.end > 65535
    ) {
      submitError.value = new Error(`第 ${i + 1} 段允许端口无效，请填写 1–65535 的整数`)
      return
    }
    if (r.start > r.end) {
      submitError.value = new Error(`第 ${i + 1} 段允许端口起始值（${r.start}）不能大于结束值（${r.end}）`)
      return
    }
  }

  const commonFields: Schemas['FrpsFields'] = {
    name: form.name.trim(),
    public_host: form.public_host.trim(),
    bind_addr: form.bind_addr.trim() || '0.0.0.0',
    bind_port: form.bind_port,
    kcp_bind_port: form.kcp_bind_port,
    quic_bind_port: form.quic_bind_port,
    vhost_http_port: form.vhost_http_port,
    vhost_https_port: form.vhost_https_port,
    tcpmux_connect_port: form.tcpmux_connect_port,
    subdomain_host: form.subdomain_host.trim(),
    allow_ports: form.allow_ports.map((p) => ({ start: p.start, end: p.end })),
    options: buildOptions(),
  }

  let patchBody: Schemas['FrpsPatch'] | null = null
  let onlyNameChanged = false
  if (isEdit.value && props.editing) {
    const e = props.editing
    const diff = buildPatchForEditing(e, commonFields)
    if (Object.keys(diff.patch).length === 0) {
      message.info('未修改任何配置')
      emit('update:show', false)
      return
    }
    onlyNameChanged = diff.onlyNameChanged
    patchBody = diff.patch
    if (!onlyNameChanged) {
      const ok = await confirm({
        title: '确认保存并重启 frps？',
        content: `修改「${e.name}」的配置会导致 frps 进程重启，当前关联的 ${e.frpc_count} 个客户端与 ${e.tunnel_count} 条隧道将短暂断线重连。确认继续？`,
        confirmText: '保存并重启',
        danger: false,
      })
      if (!ok) return
    }
  }

  saving.value = true
  submitError.value = null
  affectedTargets.value = []
  try {
    let saved: Frps
    if (isEdit.value && props.editing && patchBody) {
      saved = await unwrap(
        api.PATCH('/frps/{id}', {
          params: { path: { id: props.editing.id } },
          body: patchBody,
        }),
      )
      emit('saved', saved, false, !onlyNameChanged)
    } else {
      const body: Schemas['FrpsCreate'] = {
        ...commonFields,
        node_id: form.node_id,
        name: form.name.trim(),
        public_host: form.public_host.trim(),
        bind_port: form.bind_port,
      }
      if (form.auth_token.trim()) body.auth_token = form.auth_token.trim()
      if (form.frp_version.trim()) body.frp_version = form.frp_version.trim()
      saved = await unwrap(api.POST('/frps', { body }))
      emit('saved', saved, true, true)
    }
    emit('update:show', false)
  } catch (err) {
    submitError.value = err
    if (
      err instanceof ApiError &&
      (err.code === 'tunnels_affected' || err.code === 'clients_affected') &&
      err.fields.length > 0
    ) {
      void resolveAffectedTargets(err.code, err.fields)
    }
  } finally {
    saving.value = false
  }
}

function goEnrollFrpsNode() {
  emit('update:show', false)
  void router.push({ name: 'devices', query: { action: 'enroll', role: 'frps' } })
}

async function resolveAffectedTargets(
  code: 'tunnels_affected' | 'clients_affected',
  fields: Array<{ field: string; code: string; message: string }>,
) {
  const errRef = submitError.value
  if (code === 'clients_affected') {
    const frpcMap = new Map<string, string>()
    try {
      const frpcRes = await unwrap(api.GET('/frpc'))
      for (const c of frpcRes.items) frpcMap.set(c.id, c.name)
    } catch {
      // 忽略辅助名称查询失败
    }
    if (submitError.value !== errRef) return
    affectedTargets.value = fields.map((f) => {
      const name = frpcMap.get(f.field)
      return name
        ? { id: f.field, kind: 'frpc', name, message: f.message }
        : { id: f.field, kind: 'unknown', name: f.field, message: f.message }
    })
    return
  }

  const visitorMap = new Map<string, string>()
  const tunnelMap = new Map<string, string>()
  try {
    const visitorsRes = await unwrap(api.GET('/visitors'))
    for (const v of visitorsRes.items) visitorMap.set(v.id, v.name ?? v.id)
  } catch {
    // 忽略辅助名称查询失败
  }
  const missingForVisitors = fields.filter((f) => !visitorMap.has(f.field))
  if (missingForVisitors.length > 0) {
    try {
      let page = 1
      while (true) {
        const res = await unwrap(
          api.GET('/tunnels', {
            params: { query: { page, page_size: 100 } },
          }),
        )
        for (const t of res.items) tunnelMap.set(t.id, t.name ?? t.id)
        if (tunnelMap.size >= res.total || res.items.length === 0) break
        page += 1
      }
    } catch {
      // 忽略辅助名称查询失败
    }
  }
  if (submitError.value !== errRef) return
  affectedTargets.value = fields.map((f) => {
    const vName = visitorMap.get(f.field)
    if (vName) return { id: f.field, kind: 'visitor', name: vName, message: f.message }
    const tName = tunnelMap.get(f.field)
    if (tName) return { id: f.field, kind: 'tunnel', name: tName, message: f.message }
    return { id: f.field, kind: 'unknown', name: f.field, message: f.message }
  })
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="isEdit ? `编辑服务端：${editing?.name}` : '新建服务端（frps）'"
    :aria-label="isEdit ? `编辑服务端：${editing?.name}` : '新建服务端（frps）'"
    :mask-closable="!saving"
    :close-on-esc="!saving"
    :closable="!saving"
    style="width: min(680px, calc(100vw - 24px))"
    @update:show="(v) => !v && close()"
  >
    <div class="frps-form-wrap">
      <NAlert
        v-if="isEdit && editing && editPatchState.onlyNameChanged"
        type="info"
        title="仅修改服务端名称不会重启 frps"
        class="form-alert"
      >
        本次仅修改名称，保存后不会重启进程，当前关联的 {{ editing.frpc_count }} 个 frpc 与
        {{ editing.tunnel_count }} 条隧道不受影响。
      </NAlert>
      <NAlert
        v-else-if="isEdit && editing"
        type="warning"
        title="修改运行或监听参数将重启 frps（仅改名称不重启）"
        class="form-alert"
      >
        <template #icon>
          <NIcon :component="AlertTriangle" aria-hidden="true" />
        </template>
        frps 修改端口或运行参数不支持热重载，保存后会重启进程（当前关联 {{ editing.frpc_count }} 个 frpc、
        {{ editing.tunnel_count }} 条隧道）；若仅修改名称则不会重启。若端口范围或域名收缩导致现有隧道失效，保存将被拒绝。
      </NAlert>

      <ErrorAlert v-if="!isEdit && nodesError" :error="nodesError" retryable @retry="loadEligibleNodes" />

      <NAlert
        v-if="!isEdit && !nodesLoading && !nodesError && eligibleNodes.length === 0"
        type="info"
        title="尚无可用的服务端节点"
        class="form-alert"
      >
        <div class="no-node-tip">
          <span>请先在「设备」页面创建角色为 frps 或 hybrid 的注册码，并在公网服务器上安装 agent。</span>
          <NButton size="small" type="primary" secondary @click="goEnrollFrpsNode">
            前往创建注册码
          </NButton>
        </div>
      </NAlert>

      <ErrorAlert :error="submitError" />

      <NAlert
        v-if="affectedTargets.length > 0"
        type="info"
        title="受影响的对象（隧道 / 访问端 / frpc 连接）"
        class="form-alert"
      >
        <ul style="margin: 0; padding-left: 18px; font-size: 13px">
          <li v-for="(item, idx) in affectedTargets" :key="`${item.id}-${idx}`">
            <span>{{
              item.kind === 'visitor'
                ? '访问端'
                : item.kind === 'tunnel'
                  ? '隧道'
                  : item.kind === 'frpc'
                    ? 'frpc 连接'
                    : '对象'
            }}</span>
            「{{ item.name }}」（<span class="mono">{{ item.id }}</span>）：{{ item.message }}
          </li>
        </ul>
      </NAlert>

      <NForm label-placement="top" :disabled="saving" @submit.prevent="handleSubmit">
        <NFormItem
          v-if="!isEdit"
          label="部署节点"
          required
          :validation-status="fieldErrors.node_id ? 'error' : undefined"
          :feedback="fieldErrors.node_id"
        >
          <NSelect
            v-model:value="form.node_id"
            :options="nodeOptions"
            :loading="nodesLoading"
            placeholder="选择角色为 frps 或 hybrid 的节点"
            filterable
          />
        </NFormItem>

        <div class="form-row-2">
          <NFormItem
            label="服务端名称"
            required
            :validation-status="fieldErrors.name ? 'error' : undefined"
            :feedback="fieldErrors.name"
          >
            <NInput v-model:value="form.name" placeholder="例如：香港公网节点" maxlength="64" />
          </NFormItem>

          <NFormItem
            label="公网地址（public_host）"
            required
            :validation-status="fieldErrors.public_host ? 'error' : undefined"
            :feedback="fieldErrors.public_host || 'frpc 连接与生成访问地址使用的公网域名或 IP'"
          >
            <NInput v-model:value="form.public_host" placeholder="例如：frp.example.com 或 1.2.3.4" />
          </NFormItem>
        </div>

        <div class="form-row-2">
          <NFormItem
            label="监听地址（bind_addr）"
            :validation-status="fieldErrors.bind_addr ? 'error' : undefined"
            :feedback="fieldErrors.bind_addr"
          >
            <NInput v-model:value="form.bind_addr" placeholder="0.0.0.0" />
          </NFormItem>

          <NFormItem
            label="主监听端口（bind_port）"
            required
            :validation-status="fieldErrors.bind_port ? 'error' : undefined"
            :feedback="fieldErrors.bind_port"
          >
            <NInputNumber v-model:value="form.bind_port" :min="1" :max="65535" :precision="0" style="width: 100%" />
          </NFormItem>
        </div>

        <div v-if="!isEdit" class="form-row-2">
          <NFormItem
            label="连接密钥（auth_token）"
            :validation-status="fieldErrors.auth_token ? 'error' : undefined"
            :feedback="fieldErrors.auth_token || '留空则由面板自动生成高强度随机密钥（至少 16 位）'"
          >
            <NInput
              v-model:value="form.auth_token"
              type="password"
              show-password-on="click"
              placeholder="留空自动生成"
            />
          </NFormItem>

          <NFormItem
            label="frp 版本（可选）"
            :validation-status="fieldErrors.frp_version ? 'error' : undefined"
            :feedback="fieldErrors.frp_version || '留空使用系统基准版本'"
          >
            <NInput v-model:value="form.frp_version" placeholder="例如：0.72.1（留空用基准版本）" />
          </NFormItem>
        </div>

        <div class="form-row-2">
          <NFormItem
            label="子域名根域名（subdomain_host）"
            :validation-status="fieldErrors.subdomain_host ? 'error' : undefined"
            :feedback="fieldErrors.subdomain_host || '隧道使用 subdomain 时必填，如 t.example.com'"
          >
            <NInput v-model:value="form.subdomain_host" placeholder="例如：t.example.com" />
          </NFormItem>

          <NFormItem
            label="tcpmux 连接端口（tcpmux_connect_port）"
            :validation-status="fieldErrors.tcpmux_connect_port ? 'error' : undefined"
            :feedback="fieldErrors.tcpmux_connect_port"
          >
            <NInputNumber
              v-model:value="form.tcpmux_connect_port"
              :min="1"
              :max="65535"
              :precision="0"
              clearable
              placeholder="可选"
              style="width: 100%"
            />
          </NFormItem>
        </div>

        <div class="form-row-4">
          <NFormItem label="HTTP 端口" :validation-status="fieldErrors.vhost_http_port ? 'error' : undefined" :feedback="fieldErrors.vhost_http_port">
            <NInputNumber v-model:value="form.vhost_http_port" :min="1" :max="65535" :precision="0" clearable placeholder="如 80" style="width: 100%" />
          </NFormItem>
          <NFormItem label="HTTPS 端口" :validation-status="fieldErrors.vhost_https_port ? 'error' : undefined" :feedback="fieldErrors.vhost_https_port">
            <NInputNumber v-model:value="form.vhost_https_port" :min="1" :max="65535" :precision="0" clearable placeholder="如 443" style="width: 100%" />
          </NFormItem>
          <NFormItem label="KCP 端口" :validation-status="fieldErrors.kcp_bind_port ? 'error' : undefined" :feedback="fieldErrors.kcp_bind_port">
            <NInputNumber v-model:value="form.kcp_bind_port" :min="1" :max="65535" :precision="0" clearable placeholder="可选" style="width: 100%" />
          </NFormItem>
          <NFormItem label="QUIC 端口" :validation-status="fieldErrors.quic_bind_port ? 'error' : undefined" :feedback="fieldErrors.quic_bind_port">
            <NInputNumber v-model:value="form.quic_bind_port" :min="1" :max="65535" :precision="0" clearable placeholder="可选" style="width: 100%" />
          </NFormItem>
        </div>

        <NFormItem
          label="允许隧道使用的端口范围（allow_ports）"
          :validation-status="fieldErrors.allow_ports ? 'error' : undefined"
          :feedback="fieldErrors.allow_ports || '为空表示不限制端口范围'"
        >
          <div class="allow-ports-box">
            <div v-for="(range, idx) in form.allow_ports" :key="idx" class="port-range-row">
              <NInputNumber v-model:value="range.start" :min="1" :max="65535" :precision="0" placeholder="起始端口" />
              <span class="port-sep">—</span>
              <NInputNumber v-model:value="range.end" :min="1" :max="65535" :precision="0" placeholder="结束端口" />
              <NButton quaternary type="error" aria-label="删除端口范围" @click="removePortRange(idx)">
                <template #icon>
                  <NIcon :component="Trash2" aria-hidden="true" />
                </template>
              </NButton>
            </div>
            <NButton size="small" secondary @click="addPortRange">
              <template #icon>
                <NIcon :component="Plus" aria-hidden="true" />
              </template>
              添加端口段
            </NButton>
          </div>
        </NFormItem>

        <div class="advanced-section">
          <NButton
            secondary
            block
            class="collapse-toggle-btn"
            :aria-expanded="advancedExpanded"
            aria-controls="frps-advanced-panel"
            @click="advancedExpanded = !advancedExpanded"
          >
            <template #icon>
              <NIcon :component="advancedExpanded ? ChevronDown : ChevronRight" aria-hidden="true" />
            </template>
            高级选项（传输、连接限制与日志）
          </NButton>
          <div v-show="advancedExpanded" id="frps-advanced-panel" class="advanced-panel">
            <div class="form-row-2">
              <NFormItem label="代理监听地址（proxy_bind_addr）">
                <NInput v-model:value="form.proxy_bind_addr" placeholder="留空默认 0.0.0.0" />
              </NFormItem>
              <NFormItem label="单客户端最大端口数（max_ports_per_client）">
                <NInputNumber v-model:value="form.max_ports_per_client" :min="0" :precision="0" clearable placeholder="0 表示不限" style="width: 100%" />
              </NFormItem>
            </div>

            <div class="form-row-3">
              <NFormItem label="HTTP 超时（秒）">
                <NInputNumber v-model:value="form.vhost_http_timeout" :min="1" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
              <NFormItem label="用户连接超时（秒）">
                <NInputNumber v-model:value="form.user_conn_timeout" :min="1" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
              <NFormItem label="UDP 包大小（同步给 frpc）">
                <NInputNumber v-model:value="form.udp_packet_size" :min="1" :precision="0" clearable placeholder="默认 1500" style="width: 100%" />
              </NFormItem>
            </div>

            <div class="form-row-3">
              <NFormItem label="TCP 多路复用（tcp_mux）">
                <NSelect
                  :value="boolToSelect(form.tcp_mux)"
                  :options="triStateBoolOptions"
                  @update:value="(v) => (form.tcp_mux = selectToBool(v))"
                />
              </NFormItem>
              <NFormItem label="强制 TLS（tls_force）">
                <NSelect
                  :value="boolToSelect(form.tls_force)"
                  :options="triStateBoolOptions"
                  @update:value="(v) => (form.tls_force = selectToBool(v))"
                />
              </NFormItem>
              <NFormItem label="tcpmux 透传">
                <NSelect
                  :value="boolToSelect(form.tcpmux_passthrough)"
                  :options="triStateBoolOptions"
                  @update:value="(v) => (form.tcpmux_passthrough = selectToBool(v))"
                />
              </NFormItem>
            </div>

            <div class="form-row-3">
              <NFormItem label="最大连接池（max_pool_count）">
                <NInputNumber v-model:value="form.max_pool_count" :min="0" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
              <NFormItem label="心跳超时（秒）">
                <NInputNumber v-model:value="form.heartbeat_timeout" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
              <NFormItem label="向客户端返回详细错误">
                <NSelect
                  :value="boolToSelect(form.detailed_errors_to_client)"
                  :options="triStateBoolOptions"
                  @update:value="(v) => (form.detailed_errors_to_client = selectToBool(v))"
                />
              </NFormItem>
            </div>

            <div class="form-row-2">
              <NFormItem label="日志级别（log_level）">
                <NSelect
                  :value="form.log_level ?? ''"
                  :options="logLevelOptions"
                  @update:value="(v) => (form.log_level = v || null)"
                />
              </NFormItem>
              <NFormItem label="日志保留天数（1–90）">
                <NInputNumber v-model:value="form.log_max_days" :min="1" :max="90" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
            </div>
          </div>
        </div>
      </NForm>
    </div>

    <template #footer>
      <NSpace justify="end">
        <NButton :disabled="saving" @click="close">取消</NButton>
        <NButton
          type="primary"
          :loading="saving"
          :disabled="!isEdit && eligibleNodes.length === 0"
          @click="handleSubmit"
        >
          {{ isEdit ? (editPatchState.hasRestartChanges ? '保存并重启 frps' : '保存修改') : '创建 frps' }}
        </NButton>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped>
.frps-form-wrap {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.form-alert {
  margin-bottom: 4px;
}

.no-node-tip {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.form-row-2 {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 0 12px;
}

.form-row-3 {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 0 12px;
}

.form-row-4 {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 0 12px;
}

@media (max-width: 640px) {
  .form-row-2,
  .form-row-3,
  .form-row-4 {
    grid-template-columns: 1fr;
  }
}

.allow-ports-box {
  display: flex;
  flex-direction: column;
  gap: 8px;
  width: 100%;
}

.port-range-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.port-sep {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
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
</style>
