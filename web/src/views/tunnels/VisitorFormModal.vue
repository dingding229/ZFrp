<script setup lang="ts">
import { ChevronDown, ChevronRight } from 'lucide-vue-next'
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
  NSwitch,
  useMessage,
  type SelectOption,
} from 'naive-ui'
import { computed, reactive, ref, watch } from 'vue'
import { api, getFieldErrors, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert } from '@/components'
import type { Tunnel } from './tunnelMeta'

type Visitor = Schemas['Visitor']
type Frpc = Schemas['Frpc']
type VisitorOptions = Schemas['VisitorOptions']

const props = defineProps<{
  show: boolean
  editing: Visitor | null
  defaultTunnelId?: string
  defaultTunnel?: Tunnel | null
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  saved: [visitor: Visitor, created: boolean]
}>()

const message = useMessage()

const saving = ref(false)
const advancedExpanded = ref(false)
const initialOptionsSnapshot = ref('')
const submitError = ref<unknown>(null)
const fieldErrors = computed(() => getFieldErrors(submitError.value))

const allPrivateTunnels = ref<Tunnel[]>([])
const allFrpcList = ref<Frpc[]>([])
const refsLoading = ref(false)
const refsError = ref<unknown>(null)
let refsSeq = 0

const form = reactive({
  tunnel_id: '',
  frpc_id: '',
  name: '',
  enabled: true,
  bind_addr: '127.0.0.1',
  bind_port: null as number | null,
  use_encryption: false,
  use_compression: false,
  protocol: '' as '' | 'quic' | 'kcp',
  keep_tunnel_open: false,
  max_retries_an_hour: null as number | null,
  min_retry_interval: null as number | null,
})

const isEdit = computed(() => props.editing !== null)

const privateTunnels = computed(() => {
  const map = new Map<string, Tunnel>()
  if (props.defaultTunnel && ['stcp', 'sudp', 'xtcp'].includes(props.defaultTunnel.type)) {
    map.set(props.defaultTunnel.id, props.defaultTunnel)
  }
  for (const t of allPrivateTunnels.value) {
    map.set(t.id, t)
  }
  return [...map.values()]
})

const selectedTunnel = computed(
  () => privateTunnels.value.find((t) => t.id === form.tunnel_id) ?? null,
)

const isXtcp = computed(() => {
  if (props.editing) return props.editing.type === 'xtcp'
  return selectedTunnel.value?.type === 'xtcp'
})

const tunnelOptions = computed<SelectOption[]>(() =>
  privateTunnels.value.map((t) => ({
    label: `${t.name}（${t.type.toUpperCase()} · frps：${t.frps_name}）`,
    value: t.id,
  })),
)

// 必须与目标隧道在同一台 frps 上，且跳过正在删除的 frpc
const eligibleFrpcOptions = computed<SelectOption[]>(() => {
  const frpsId = selectedTunnel.value?.frps_id
  const filtered = frpsId
    ? allFrpcList.value.filter((c) => c.frps_id === frpsId)
    : allFrpcList.value
  return filtered.map((c) => ({
    label: c.instance.deleting
      ? `${c.name}（设备：${c.instance.node_name} · frps：${c.frps_name} · 正在删除，不可选用）`
      : `${c.name}（设备：${c.instance.node_name} · frps：${c.frps_name}）`,
    value: c.id,
    disabled: Boolean(c.instance.deleting),
  }))
})

async function fetchPrivateTunnelsByType(type: 'stcp' | 'sudp' | 'xtcp'): Promise<Tunnel[]> {
  const list: Tunnel[] = []
  let page = 1
  while (true) {
    const res = await unwrap(
      api.GET('/tunnels', { params: { query: { type, page, page_size: 100 } } }),
    )
    list.push(...res.items)
    if (list.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return list
}

function pickDefaultFrpcForTunnel(t: Tunnel | null): string {
  const usable = allFrpcList.value.filter((c) => !c.instance.deleting)
  if (!t) return usable[0]?.id ?? ''
  const matched =
    usable.find((c) => c.frps_id === t.frps_id && c.id !== t.frpc_id) ??
    usable.find((c) => c.frps_id === t.frps_id)
  return matched?.id ?? ''
}

async function loadOptions() {
  const seq = ++refsSeq
  refsLoading.value = true
  refsError.value = null
  try {
    const [stcpList, sudpList, xtcpList, frpcRes] = await Promise.all([
      fetchPrivateTunnelsByType('stcp'),
      fetchPrivateTunnelsByType('sudp'),
      fetchPrivateTunnelsByType('xtcp'),
      unwrap(api.GET('/frpc')),
    ])
    if (seq !== refsSeq) return
    const merged = new Map<string, Tunnel>()
    if (props.defaultTunnel && ['stcp', 'sudp', 'xtcp'].includes(props.defaultTunnel.type)) {
      merged.set(props.defaultTunnel.id, props.defaultTunnel)
    }
    for (const t of [...stcpList, ...sudpList, ...xtcpList]) {
      merged.set(t.id, t)
    }
    allPrivateTunnels.value = [...merged.values()]
    allFrpcList.value = frpcRes.items

    if (!isEdit.value) {
      const tunnelIds = new Set(privateTunnels.value.map((t) => t.id))
      if (!form.tunnel_id || !tunnelIds.has(form.tunnel_id)) {
        if (props.defaultTunnelId && tunnelIds.has(props.defaultTunnelId)) {
          form.tunnel_id = props.defaultTunnelId
        } else {
          form.tunnel_id = privateTunnels.value[0]?.id ?? ''
        }
      }
      const target = privateTunnels.value.find((t) => t.id === form.tunnel_id) ?? null
      if (target && !form.name.trim()) {
        form.name = `${target.name}-visitor`
      }
      const eligibleIds = new Set(
        (target
          ? allFrpcList.value.filter((c) => c.frps_id === target.frps_id && !c.instance.deleting)
          : allFrpcList.value.filter((c) => !c.instance.deleting)
        ).map((c) => c.id),
      )
      if (!form.frpc_id || !eligibleIds.has(form.frpc_id)) {
        form.frpc_id = pickDefaultFrpcForTunnel(target)
      }
    }
  } catch (err) {
    if (seq !== refsSeq) return
    refsError.value = err
  } finally {
    if (seq === refsSeq) refsLoading.value = false
  }
}

const xtcpProtocolOptions: SelectOption[] = [
  { label: '默认（quic）', value: '' },
  { label: 'quic', value: 'quic' },
  { label: 'kcp', value: 'kcp' },
]

watch(
  () => props.show,
  (open) => {
    if (!open) return
    submitError.value = null
    advancedExpanded.value = false
    if (props.editing) {
      const e = props.editing
      form.tunnel_id = e.tunnel_id
      form.frpc_id = e.frpc_id
      form.name = e.name ?? ''
      form.enabled = e.enabled
      form.bind_addr = e.bind_addr || '127.0.0.1'
      form.bind_port = e.bind_port ?? null
      const opts = e.options ?? {}
      form.use_encryption = opts.use_encryption ?? false
      form.use_compression = opts.use_compression ?? false
      form.protocol = opts.protocol ?? ''
      form.keep_tunnel_open = opts.keep_tunnel_open ?? false
      form.max_retries_an_hour = opts.max_retries_an_hour ?? null
      form.min_retry_interval = opts.min_retry_interval ?? null
      initialOptionsSnapshot.value = JSON.stringify(buildOptions())
    } else {
      const tid = props.defaultTunnelId || ''
      form.tunnel_id = tid
      const t = props.defaultTunnel && props.defaultTunnel.id === tid ? props.defaultTunnel : null
      form.frpc_id = ''
      form.name = t ? `${t.name}-visitor` : ''
      form.enabled = true
      form.bind_addr = '127.0.0.1'
      form.bind_port = null
      form.use_encryption = false
      form.use_compression = false
      form.protocol = ''
      form.keep_tunnel_open = false
      form.max_retries_an_hour = null
      form.min_retry_interval = null
      initialOptionsSnapshot.value = ''
      void loadOptions()
    }
  },
  { immediate: true },
)

watch(
  () => form.tunnel_id,
  (tid) => {
    if (isEdit.value || !tid) return
    const t = privateTunnels.value.find((item) => item.id === tid) ?? null
    if (!t) return
    const valid = allFrpcList.value.some(
      (c) => c.id === form.frpc_id && c.frps_id === t.frps_id && !c.instance.deleting,
    )
    if (!valid) {
      form.frpc_id = pickDefaultFrpcForTunnel(t)
    }
  },
)

function buildOptions(): VisitorOptions {
  const opts: VisitorOptions = {}
  if (form.use_encryption) opts.use_encryption = true
  if (form.use_compression) opts.use_compression = true
  if (isXtcp.value) {
    if (form.protocol) opts.protocol = form.protocol
    if (form.keep_tunnel_open) opts.keep_tunnel_open = true
    if (form.max_retries_an_hour !== null) opts.max_retries_an_hour = form.max_retries_an_hour
    if (form.min_retry_interval !== null) opts.min_retry_interval = form.min_retry_interval
  }
  return opts
}

async function handleSubmit() {
  submitError.value = null
  if (!isEdit.value && (!form.tunnel_id || !form.frpc_id)) {
    submitError.value = new Error('请选择目标安全隧道以及同一 frps 下的访问端 frpc')
    return
  }
  if (!form.name.trim()) {
    submitError.value = new Error('请填写访问端名称')
    return
  }
  if (!form.bind_port) {
    submitError.value = new Error('请填写本地绑定端口（bind_port）')
    return
  }

  saving.value = true
  try {
    let saved: Visitor
    if (isEdit.value && props.editing) {
      const e = props.editing
      const nextName = form.name.trim()
      const nextBindAddr = form.bind_addr.trim() || '127.0.0.1'
      const nextOpts = buildOptions()
      const patchFields: Partial<Schemas['VisitorFields']> = {}
      if (nextName !== (e.name ?? '')) patchFields.name = nextName
      if (form.enabled !== e.enabled) patchFields.enabled = form.enabled
      if (nextBindAddr !== (e.bind_addr || '127.0.0.1')) patchFields.bind_addr = nextBindAddr
      if (form.bind_port !== (e.bind_port ?? null)) patchFields.bind_port = form.bind_port
      if (JSON.stringify(nextOpts) !== initialOptionsSnapshot.value) {
        patchFields.options = nextOpts
      }
      if (Object.keys(patchFields).length === 0) {
        message.info('未修改任何配置')
        emit('update:show', false)
        return
      }
      // schema.d.ts 中 VisitorPatch 为 VisitorFields & Record<string, never>，此处断言用于发送真实部分更新
      saved = await unwrap(
        api.PATCH('/visitors/{id}', {
          params: { path: { id: e.id } },
          body: patchFields as Schemas['VisitorPatch'],
        }),
      )
      emit('saved', saved, false)
    } else {
      saved = await unwrap(
        api.POST('/visitors', {
          body: {
            frpc_id: form.frpc_id,
            tunnel_id: form.tunnel_id,
            name: form.name.trim(),
            enabled: form.enabled,
            bind_addr: form.bind_addr.trim() || '127.0.0.1',
            bind_port: form.bind_port,
            options: buildOptions(),
          },
        }),
      )
      emit('saved', saved, true)
    }
    emit('update:show', false)
  } catch (err) {
    submitError.value = err
  } finally {
    saving.value = false
  }
}

function close() {
  if (saving.value) return
  emit('update:show', false)
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="isEdit ? `编辑访问端：${editing?.name}` : '新建访问端（Visitor）'"
    :aria-label="isEdit ? `编辑访问端：${editing?.name}` : '新建访问端（Visitor）'"
    :mask-closable="!saving"
    :close-on-esc="!saving"
    :closable="!saving"
    style="width: min(560px, calc(100vw - 24px))"
    @update:show="(v) => !v && close()"
  >
    <div class="visitor-form-wrap">
      <ErrorAlert v-if="!isEdit && refsError" :error="refsError" retryable @retry="loadOptions" />

      <NAlert v-if="!isEdit && !refsLoading && !refsError && privateTunnels.length === 0" type="info">
        当前没有 stcp、sudp 或 xtcp 隧道。请先创建此类安全隧道后再添加访问端。
      </NAlert>

      <ErrorAlert :error="submitError" />

      <NForm label-placement="top" :disabled="saving" @submit.prevent="handleSubmit">
        <template v-if="!isEdit">
          <NFormItem
            label="目标安全隧道（stcp / sudp / xtcp）"
            required
            :validation-status="fieldErrors.tunnel_id ? 'error' : undefined"
            :feedback="fieldErrors.tunnel_id"
          >
            <NSelect
              v-model:value="form.tunnel_id"
              :options="tunnelOptions"
              :loading="refsLoading"
              placeholder="选择目标隧道"
              filterable
            />
          </NFormItem>

          <NFormItem
            label="访问端所属 frpc（必须连接同一台 frps）"
            required
            :validation-status="fieldErrors.frpc_id ? 'error' : undefined"
            :feedback="fieldErrors.frpc_id"
          >
            <NSelect
              :value="form.frpc_id || null"
              :options="eligibleFrpcOptions"
              :loading="refsLoading"
              placeholder="选择访问端设备连接"
              filterable
              @update:value="(v: string | null) => (form.frpc_id = v ?? '')"
            />
          </NFormItem>
        </template>

        <div class="form-row-2">
          <NFormItem
            label="访问端名称"
            required
            :validation-status="fieldErrors.name ? 'error' : undefined"
            :feedback="fieldErrors.name"
          >
            <NInput v-model:value="form.name" placeholder="例如：本地访问 SSH" maxlength="64" />
          </NFormItem>

          <NFormItem label="启用状态">
            <NSwitch v-model:value="form.enabled" aria-label="启用状态" />
          </NFormItem>
        </div>

        <div class="form-row-2">
          <NFormItem label="本地监听地址（bind_addr）">
            <NInput v-model:value="form.bind_addr" placeholder="127.0.0.1" />
          </NFormItem>

          <NFormItem
            label="本地监听端口（bind_port）"
            required
            :validation-status="fieldErrors.bind_port ? 'error' : undefined"
            :feedback="fieldErrors.bind_port"
          >
            <NInputNumber
              v-model:value="form.bind_port"
              :min="1"
              :max="65535"
              :precision="0"
              placeholder="如 16000"
              style="width: 100%"
            />
          </NFormItem>
        </div>

        <div class="advanced-section">
          <NButton
            secondary
            block
            class="collapse-toggle-btn"
            :aria-expanded="advancedExpanded"
            aria-controls="visitor-advanced-panel"
            @click="advancedExpanded = !advancedExpanded"
          >
            <template #icon>
              <NIcon :component="advancedExpanded ? ChevronDown : ChevronRight" aria-hidden="true" />
            </template>
            高级选项（加密、压缩、XTCP 参数）
          </NButton>
          <div v-show="advancedExpanded" id="visitor-advanced-panel" class="advanced-panel">
            <div class="form-row-2">
              <NFormItem label="传输加密（use_encryption）">
                <NSwitch v-model:value="form.use_encryption" aria-label="传输加密" />
              </NFormItem>
              <NFormItem label="传输压缩（use_compression）">
                <NSwitch v-model:value="form.use_compression" aria-label="传输压缩" />
              </NFormItem>
            </div>

            <template v-if="isXtcp">
              <div class="form-row-2">
                <NFormItem label="XTCP 传输协议">
                  <NSelect v-model:value="form.protocol" :options="xtcpProtocolOptions" />
                </NFormItem>
                <NFormItem label="保持隧道常开（keep_tunnel_open）">
                  <NSwitch v-model:value="form.keep_tunnel_open" aria-label="保持隧道常开" />
                </NFormItem>
              </div>
              <div class="form-row-2">
                <NFormItem label="每小时最大重试次数">
                  <NInputNumber v-model:value="form.max_retries_an_hour" :min="1" :precision="0" clearable style="width: 100%" />
                </NFormItem>
                <NFormItem label="最小重试间隔（秒）">
                  <NInputNumber v-model:value="form.min_retry_interval" :min="1" :precision="0" clearable style="width: 100%" />
                </NFormItem>
              </div>
            </template>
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
          :disabled="!isEdit && (privateTunnels.length === 0 || eligibleFrpcOptions.length === 0)"
          @click="handleSubmit"
        >
          {{ isEdit ? '保存修改' : '创建访问端' }}
        </NButton>
      </NSpace>
    </template>
  </NModal>
</template>

<style scoped>
.visitor-form-wrap {
  display: flex;
  flex-direction: column;
  gap: 10px;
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
