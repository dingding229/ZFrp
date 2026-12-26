<script setup lang="ts">
import { AlertTriangle, ChevronDown, ChevronRight } from 'lucide-vue-next'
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
import { api, getFieldErrors, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert } from '@/components'
import { useConfirm } from '@/composables/useConfirm'

type Frpc = Schemas['Frpc']
type FrpcOptions = Schemas['FrpcOptions']
type FrpcTransport = Schemas['FrpcTransport']
type Frps = Schemas['Frps']
type NodeItem = Schemas['Node']

const props = defineProps<{
  show: boolean
  editing: Frpc | null
  defaultNodeId?: string
  defaultFrpsId?: string
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  saved: [frpc: Frpc, created: boolean, restarted?: boolean]
}>()

const router = useRouter()
const message = useMessage()
const confirm = useConfirm()

const saving = ref(false)
const advancedExpanded = ref(false)
const initialOptionsSnapshot = ref('')
const submitError = ref<unknown>(null)
const fieldErrors = computed(() => getFieldErrors(submitError.value))
const allEligibleNodes = ref<NodeItem[]>([])
const allFrpsList = ref<Frps[]>([])
const refsLoading = ref(false)
const refsError = ref<unknown>(null)
let refsSeq = 0

const form = reactive({
  node_id: '',
  frps_id: '',
  name: '',
  transport_protocol: 'tcp' as FrpcTransport,
  frp_version: '',
  // options
  server_addr_override: '',
  dns_server: '',
  nat_hole_stun_server: '',
  pool_count: null as number | null,
  dial_server_timeout: null as number | null,
  heartbeat_interval: null as number | null,
  heartbeat_timeout: null as number | null,
  log_level: null as NonNullable<FrpcOptions['log_level']> | null,
  log_max_days: null as number | null,
})

const isEdit = computed(() => props.editing !== null)

const eligibleNodes = computed(() => allEligibleNodes.value)

const nodeOptions = computed<SelectOption[]>(() =>
  eligibleNodes.value.map((n) => ({
    label: `${n.name}（${n.role} · ${n.online ? '在线' : '离线'}）`,
    value: n.id,
  })),
)

const frpsOptions = computed<SelectOption[]>(() =>
  allFrpsList.value.map((f) => ({
    label: f.instance.deleting
      ? `${f.name}（${f.public_host}:${f.bind_port} · 正在删除，不可选用）`
      : `${f.name}（${f.public_host}:${f.bind_port}）`,
    value: f.id,
    disabled: Boolean(f.instance.deleting),
  })),
)

async function fetchNodesByRole(role: 'frpc' | 'hybrid'): Promise<NodeItem[]> {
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

async function loadOptions() {
  const seq = ++refsSeq
  refsLoading.value = true
  refsError.value = null
  try {
    const [frpcNodes, hybridNodes, frpsRes] = await Promise.all([
      fetchNodesByRole('frpc'),
      fetchNodesByRole('hybrid'),
      unwrap(api.GET('/frps')),
    ])
    if (seq !== refsSeq) return
    const merged = new Map<string, NodeItem>()
    for (const n of [...frpcNodes, ...hybridNodes]) merged.set(n.id, n)
    allEligibleNodes.value = [...merged.values()]
    allFrpsList.value = frpsRes.items
    if (!isEdit.value) {
      const nodeIds = new Set(allEligibleNodes.value.map((n) => n.id))
      if (!form.node_id || !nodeIds.has(form.node_id)) {
        if (props.defaultNodeId && nodeIds.has(props.defaultNodeId)) {
          form.node_id = props.defaultNodeId
        } else {
          form.node_id = allEligibleNodes.value[0]?.id ?? ''
        }
      }
      const usableFrps = allFrpsList.value.filter((f) => !f.instance.deleting)
      const usableFrpsIds = new Set(usableFrps.map((f) => f.id))
      if (!form.frps_id || !usableFrpsIds.has(form.frps_id)) {
        if (props.defaultFrpsId && usableFrpsIds.has(props.defaultFrpsId)) {
          form.frps_id = props.defaultFrpsId
        } else if (props.defaultFrpsId) {
          const hit = allFrpsList.value.find((f) => f.id === props.defaultFrpsId)
          form.frps_id = ''
          if (hit?.instance.deleting) {
            submitError.value = new Error(
              `目标服务端「${hit.name}」正在删除中，无法新建连接，请改选其他可用服务端`,
            )
          }
        } else {
          form.frps_id = usableFrps[0]?.id ?? ''
        }
      }
    }
  } catch (err) {
    if (seq !== refsSeq) return
    refsError.value = err
  } finally {
    if (seq === refsSeq) refsLoading.value = false
  }
}

const transportOptions: SelectOption[] = [
  { label: 'tcp（默认）', value: 'tcp' },
  { label: 'kcp', value: 'kcp' },
  { label: 'quic', value: 'quic' },
  { label: 'websocket', value: 'websocket' },
  { label: 'wss', value: 'wss' },
]

const logLevelOptions: SelectOption[] = [
  { label: '默认（由系统决定）', value: '' },
  { label: 'trace', value: 'trace' },
  { label: 'debug', value: 'debug' },
  { label: 'info', value: 'info' },
  { label: 'warn', value: 'warn' },
  { label: 'error', value: 'error' },
]

watch(
  () => props.show,
  (open) => {
    if (!open) return
    submitError.value = null
    advancedExpanded.value = false
    if (props.editing) {
      const e = props.editing
      form.node_id = e.node_id
      form.frps_id = e.frps_id
      form.name = e.name
      form.transport_protocol = e.transport_protocol
      form.frp_version = ''
      const opts = e.options ?? {}
      form.server_addr_override = opts.server_addr_override ?? ''
      form.dns_server = opts.dns_server ?? ''
      form.nat_hole_stun_server = opts.nat_hole_stun_server ?? ''
      form.pool_count = opts.transport?.pool_count ?? null
      form.dial_server_timeout = opts.transport?.dial_server_timeout ?? null
      form.heartbeat_interval = opts.transport?.heartbeat_interval ?? null
      form.heartbeat_timeout = opts.transport?.heartbeat_timeout ?? null
      form.log_level = opts.log_level ?? null
      form.log_max_days = opts.log_max_days ?? null
      initialOptionsSnapshot.value = JSON.stringify(buildOptions())
    } else {
      form.node_id = props.defaultNodeId || ''
      form.frps_id = props.defaultFrpsId || ''
      form.name = ''
      form.transport_protocol = 'tcp'
      form.frp_version = ''
      form.server_addr_override = ''
      form.dns_server = ''
      form.nat_hole_stun_server = ''
      form.pool_count = null
      form.dial_server_timeout = null
      form.heartbeat_interval = null
      form.heartbeat_timeout = null
      form.log_level = null
      form.log_max_days = null
      initialOptionsSnapshot.value = ''
      void loadOptions()
    }
  },
  { immediate: true },
)

function buildOptions(): FrpcOptions {
  const opts: FrpcOptions = {}
  if (form.server_addr_override.trim()) {
    opts.server_addr_override = form.server_addr_override.trim()
  }
  if (form.dns_server.trim()) opts.dns_server = form.dns_server.trim()
  if (form.nat_hole_stun_server.trim()) {
    opts.nat_hole_stun_server = form.nat_hole_stun_server.trim()
  }
  const transport: NonNullable<FrpcOptions['transport']> = {}
  if (form.pool_count !== null) transport.pool_count = form.pool_count
  if (form.dial_server_timeout !== null) transport.dial_server_timeout = form.dial_server_timeout
  if (form.heartbeat_interval !== null) transport.heartbeat_interval = form.heartbeat_interval
  if (form.heartbeat_timeout !== null) transport.heartbeat_timeout = form.heartbeat_timeout
  if (Object.keys(transport).length > 0) opts.transport = transport
  if (form.log_level) opts.log_level = form.log_level
  if (form.log_max_days !== null) opts.log_max_days = form.log_max_days
  return opts
}

const editPatchState = computed(() => {
  if (!props.editing) {
    const emptyBody: Schemas['FrpcPatch'] = {}
    return {
      body: emptyBody,
      onlyNameChanged: false,
      hasRestartChanges: false,
    }
  }
  const e = props.editing
  const body: Schemas['FrpcPatch'] = {}
  const nextName = form.name.trim()
  if (nextName !== (e.name ?? '')) body.name = nextName
  if (form.transport_protocol !== e.transport_protocol) {
    body.transport_protocol = form.transport_protocol
  }
  const nextOpts = buildOptions()
  if (JSON.stringify(nextOpts) !== initialOptionsSnapshot.value) {
    body.options = nextOpts
  }
  const keys = Object.keys(body)
  const onlyNameChanged = keys.length === 1 && body.name !== undefined
  return {
    body,
    onlyNameChanged,
    hasRestartChanges: keys.length > 0 && !onlyNameChanged,
  }
})

function close() {
  if (saving.value) return
  emit('update:show', false)
}

async function handleSubmit() {
  submitError.value = null
  if (!isEdit.value) {
    if (!form.node_id) {
      submitError.value = new Error('请选择需要连接的设备（角色为 frpc 或 hybrid）')
      return
    }
    if (!form.frps_id) {
      submitError.value = new Error('请选择目标 frps 服务端')
      return
    }
  } else if (!form.name.trim()) {
    submitError.value = new Error('请填写连接名称')
    return
  }

  let editBody: Schemas['FrpcPatch'] | null = null
  let onlyNameChanged = false
  if (isEdit.value && props.editing) {
    const patchState = editPatchState.value
    const keys = Object.keys(patchState.body)
    if (keys.length === 0) {
      message.info('未修改任何配置')
      emit('update:show', false)
      return
    }
    onlyNameChanged = patchState.onlyNameChanged
    editBody = patchState.body
    if (!onlyNameChanged) {
      const ok = await confirm({
        title: '确认保存并重启 frpc？',
        content: `修改「${props.editing.name}」的公共参数会重启该 frpc 进程，当前关联的 ${props.editing.tunnel_count} 条隧道将短暂中断。确认继续？`,
        confirmText: '保存并重启',
      })
      if (!ok) return
    }
  }

  saving.value = true
  try {
    let saved: Frpc
    if (isEdit.value && props.editing && editBody) {
      saved = await unwrap(
        api.PATCH('/frpc/{id}', {
          params: { path: { id: props.editing.id } },
          body: editBody,
        }),
      )
      emit('saved', saved, false, !onlyNameChanged)
    } else {
      const body: Schemas['FrpcCreate'] = {
        node_id: form.node_id,
        frps_id: form.frps_id,
        transport_protocol: form.transport_protocol,
        options: buildOptions(),
      }
      if (form.name.trim()) body.name = form.name.trim()
      if (form.frp_version.trim()) body.frp_version = form.frp_version.trim()
      saved = await unwrap(api.POST('/frpc', { body }))
      emit('saved', saved, true, true)
    }
    emit('update:show', false)
  } catch (err) {
    submitError.value = err
  } finally {
    saving.value = false
  }
}

function goCreateFrps() {
  emit('update:show', false)
  void router.push({ name: 'frps', query: { action: 'create' } })
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="isEdit ? `编辑 frpc 连接：${editing?.name}` : '连接设备到服务端（新建 frpc）'"
    :aria-label="isEdit ? `编辑 frpc 连接：${editing?.name}` : '连接设备到服务端（新建 frpc）'"
    :mask-closable="!saving"
    :close-on-esc="!saving"
    :closable="!saving"
    style="width: min(600px, calc(100vw - 24px))"
    @update:show="(v) => !v && close()"
  >
    <div class="frpc-form-wrap">
      <NAlert v-if="isEdit && editPatchState.onlyNameChanged" type="info" title="仅修改连接名称不会重启 frpc">
        本次仅修改名称，保存后不会重启该 frpc 实例，当前隧道连接不受影响。
      </NAlert>
      <NAlert v-else-if="isEdit" type="warning" title="修改公共参数会重启 frpc（仅改名称不重启）">
        <template #icon>
          <NIcon :component="AlertTriangle" aria-hidden="true" />
        </template>
        frpc 公共连接参数更改无法热重载，保存后将重启该 frpc 实例并导致其隧道短暂中断；若仅修改连接名称则不会重启。
      </NAlert>

      <ErrorAlert v-if="!isEdit && refsError" :error="refsError" retryable @retry="loadOptions" />

      <NAlert
        v-if="!isEdit && !refsLoading && !refsError && allFrpsList.length === 0"
        type="info"
        title="尚无可用的 frps 服务端"
      >
        <div class="inline-tip">
          <span>请先在「服务端」页面新建一台 frps，然后再将内网设备连接到它。</span>
          <NButton size="small" type="primary" secondary @click="goCreateFrps">去新建 frps</NButton>
        </div>
      </NAlert>

      <ErrorAlert :error="submitError" />

      <NForm label-placement="top" :disabled="saving" @submit.prevent="handleSubmit">
        <template v-if="!isEdit">
          <NFormItem
            label="目标设备（frpc / hybrid）"
            required
            :validation-status="fieldErrors.node_id ? 'error' : undefined"
            :feedback="fieldErrors.node_id"
          >
            <NSelect
              v-model:value="form.node_id"
              :options="nodeOptions"
              :loading="refsLoading"
              placeholder="选择要连接的设备"
              filterable
            />
          </NFormItem>

          <NFormItem
            label="连接的服务端（frps）"
            required
            :validation-status="fieldErrors.frps_id ? 'error' : undefined"
            :feedback="fieldErrors.frps_id"
          >
            <NSelect
              :value="form.frps_id || null"
              :options="frpsOptions"
              :loading="refsLoading"
              placeholder="选择服务端"
              filterable
              @update:value="(v: string | null) => (form.frps_id = v ?? '')"
            />
          </NFormItem>
        </template>

        <div class="form-row-2">
          <NFormItem
            label="连接名称"
            :required="isEdit"
            :validation-status="fieldErrors.name ? 'error' : undefined"
            :feedback="fieldErrors.name || (isEdit ? undefined : '留空默认使用所选 frps 名称')"
          >
            <NInput v-model:value="form.name" placeholder="例如：公司内网 → 香港 frps" maxlength="64" />
          </NFormItem>

          <NFormItem
            label="传输协议（transport_protocol）"
            :validation-status="fieldErrors.transport_protocol ? 'error' : undefined"
            :feedback="fieldErrors.transport_protocol"
          >
            <NSelect v-model:value="form.transport_protocol" :options="transportOptions" />
          </NFormItem>
        </div>

        <NFormItem
          v-if="!isEdit"
          label="frp 版本（可选）"
          :validation-status="fieldErrors.frp_version ? 'error' : undefined"
          :feedback="fieldErrors.frp_version || '留空则与对应 frps 版本保持一致'"
        >
          <NInput v-model:value="form.frp_version" placeholder="留空与 frps 一致" />
        </NFormItem>

        <div class="advanced-section">
          <NButton
            secondary
            block
            class="collapse-toggle-btn"
            :aria-expanded="advancedExpanded"
            aria-controls="frpc-advanced-panel"
            @click="advancedExpanded = !advancedExpanded"
          >
            <template #icon>
              <NIcon :component="advancedExpanded ? ChevronDown : ChevronRight" aria-hidden="true" />
            </template>
            高级选项（连接地址覆盖、心跳、日志）
          </NButton>
          <div v-show="advancedExpanded" id="frpc-advanced-panel" class="advanced-panel">
            <NFormItem
              label="服务端地址覆盖（server_addr_override）"
              :feedback="'仅当设备需用内网 IP 或特定域名连接 frps 时填写'"
            >
              <NInput v-model:value="form.server_addr_override" placeholder="留空则使用 frps 的 public_host" />
            </NFormItem>

            <div class="form-row-2">
              <NFormItem label="自定义 DNS（dns_server）">
                <NInput v-model:value="form.dns_server" placeholder="可选，如 223.5.5.5" />
              </NFormItem>
              <NFormItem label="打洞 STUN 服务器（xtcp 用）">
                <NInput v-model:value="form.nat_hole_stun_server" placeholder="留空使用 frp 默认" />
              </NFormItem>
            </div>

            <div class="form-row-2">
              <NFormItem label="连接池数量（pool_count）">
                <NInputNumber v-model:value="form.pool_count" :min="0" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
              <NFormItem label="拨号超时（dial_server_timeout）">
                <NInputNumber v-model:value="form.dial_server_timeout" :min="1" :precision="0" clearable placeholder="秒" style="width: 100%" />
              </NFormItem>
            </div>

            <div class="form-row-2">
              <NFormItem label="心跳间隔（heartbeat_interval）">
                <NInputNumber v-model:value="form.heartbeat_interval" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
              <NFormItem label="心跳超时（heartbeat_timeout）">
                <NInputNumber v-model:value="form.heartbeat_timeout" :precision="0" clearable placeholder="默认" style="width: 100%" />
              </NFormItem>
            </div>

            <div class="form-row-2">
              <NFormItem label="日志级别">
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
          :disabled="!isEdit && (eligibleNodes.length === 0 || allFrpsList.length === 0)"
          @click="handleSubmit"
        >
          {{ isEdit ? (editPatchState.hasRestartChanges ? '保存并重启 frpc' : '保存修改') : '建立连接' }}
        </NButton>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped>
.frpc-form-wrap {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.inline-tip {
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

@media (max-width: 640px) {
  .form-row-2 {
    grid-template-columns: 1fr;
  }
}
</style>
