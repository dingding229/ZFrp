<script setup lang="ts">
import { AlertTriangle, KeyRound, Link2, RefreshCw, RotateCw, ShieldOff, Trash2 } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCard,
  NDrawer,
  NDrawerContent,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NSpace,
  NSpin,
  NTag,
  useMessage,
} from 'naive-ui'
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { ApiError, api, unwrap, type Schemas } from '@/api/client'
import { ConfirmDialog, EmptyState, ErrorAlert, StatusBadge } from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { useViewport } from '@/composables/useViewport'
import { formatDateTime, formatRelativeTime } from '@/utils/format'
import {
  detachNodeApi,
  findCascadeDetachFrps,
  formatDeletingWait,
  formatDetachError,
  formatOrphanRemoveError,
} from './instanceMeta'

type NodeItem = Schemas['Node']
type Frpc = Schemas['Frpc']
type Frps = Schemas['Frps']
type NodeEvent = Schemas['NodeEvent']
type OrphanInstance = Schemas['OrphanInstance']

const props = withDefaults(
  defineProps<{
    show: boolean
    node: NodeItem | null
    frpcList: Frpc[]
    frpsList?: Frps[]
    instancesKnown?: boolean
    eventRefreshTick?: number
  }>(),
  {
    frpsList: () => [],
    instancesKnown: false,
  },
)

const emit = defineEmits<{
  'update:show': [value: boolean]
  refresh: []
  reEnroll: [node: NodeItem]
  connectFrps: [node: NodeItem]
  inspectFrpc: [frpc: Frpc]
}>()

const message = useMessage()
const confirm = useConfirm()
const { isMobile } = useViewport()

const editForm = reactive({
  name: '',
  remark: '',
})
const openedProfile = ref<{ name: string; remark: string }>({ name: '', remark: '' })
const savingProfile = ref(false)
const profileError = ref<unknown>(null)

const credLoading = ref(false)
const credError = ref<unknown>(null)

const retryDeleteId = ref<string | null>(null)
const retryDeleteError = ref<unknown>(null)

const detachConfirmOpen = ref(false)
const detaching = ref(false)
const detachError = ref<unknown>(null)

const nowTick = ref(Date.now())
let waitTicker: ReturnType<typeof setInterval> | null = null

onMounted(() => {
  waitTicker = setInterval(() => {
    nowTick.value = Date.now()
  }, 30000)
})

onUnmounted(() => {
  if (waitTicker !== null) {
    clearInterval(waitTicker)
    waitTicker = null
  }
})

const events = ref<NodeEvent[]>([])
const eventsLoading = ref(false)
const eventsError = ref<unknown>(null)

const orphans = ref<OrphanInstance[]>([])
const orphansLoading = ref(false)
const orphansError = ref<unknown>(null)
const removingOrphanId = ref<string | null>(null)

let eventsSeq = 0
let orphansSeq = 0

const drawerWidth = computed(() => (isMobile.value ? '100%' : 560))

const nodeFrpcList = computed(() =>
  props.node ? props.frpcList.filter((c) => c.node_id === props.node?.id) : [],
)

const nodeFrpsList = computed(() =>
  props.node ? props.frpsList.filter((s) => s.node_id === props.node?.id) : [],
)

const deletingInstances = computed(() => [
  ...nodeFrpsList.value
    .filter((s) => s.instance.deleting)
    .map((s) => ({ id: s.id, kind: 'frps' as const, name: s.name ?? s.id, instance: s.instance })),
  ...nodeFrpcList.value
    .filter((c) => c.instance.deleting)
    .map((c) => ({ id: c.id, kind: 'frpc' as const, name: c.name, instance: c.instance })),
])

const removingOrphans = computed(() => orphans.value.filter((o) => o.removing))

const cascadeDetachFrps = computed(() => {
  if (!props.node || !props.instancesKnown) return []
  return findCascadeDetachFrps(props.node.id, props.frpsList, props.frpcList)
})

const canDetachNode = computed(
  () =>
    Boolean(props.node && !props.node.online) &&
    (deletingInstances.value.length > 0 || removingOrphans.value.length > 0),
)

async function loadEvents() {
  if (!props.node) return
  const targetId = props.node.id
  const seq = ++eventsSeq
  eventsLoading.value = true
  eventsError.value = null
  try {
    const res = await unwrap(
      api.GET('/events', {
        params: { query: { node_id: targetId, page: 1, page_size: 10 } },
      }),
    )
    if (seq !== eventsSeq || props.node?.id !== targetId) return
    events.value = res.items
  } catch (err) {
    if (seq !== eventsSeq || props.node?.id !== targetId) return
    eventsError.value = err
  } finally {
    if (seq === eventsSeq) eventsLoading.value = false
  }
}

async function loadOrphans() {
  if (!props.node) return
  const targetId = props.node.id
  const seq = ++orphansSeq
  orphansLoading.value = true
  orphansError.value = null
  try {
    const res = await unwrap(
      api.GET('/nodes/{id}/orphans', {
        params: { path: { id: targetId } },
      }),
    )
    if (seq !== orphansSeq || props.node?.id !== targetId) return
    orphans.value = res.items
  } catch (err) {
    if (seq !== orphansSeq || props.node?.id !== targetId) return
    orphans.value = []
    orphansError.value = err
  } finally {
    if (seq === orphansSeq) orphansLoading.value = false
  }
}

async function handleRemoveOrphan(item: OrphanInstance) {
  if (!props.node) return
  const ok = await confirm({
    title: `确认移除未记录的实例？`,
    content: `将通知节点「${props.node.name}」停止 ${item.kind} 实例（${item.instance_id}）并删除其本地配置文件，此操作不可恢复。若节点当前离线，将在重连后执行。`,
    confirmText: '确认移除',
    danger: true,
  })
  if (!ok) return

  removingOrphanId.value = item.instance_id
  orphansError.value = null
  try {
    await unwrap(
      api.DELETE('/nodes/{id}/orphans/{instance_id}', {
        params: { path: { id: props.node.id, instance_id: item.instance_id } },
      }),
    )
    message.success('已受理移除未记录实例')
    await loadOrphans()
    emit('refresh')
  } catch (err) {
    orphansError.value = formatOrphanRemoveError(err)
  } finally {
    removingOrphanId.value = null
  }
}

async function handleRetryDeleteInstance(kind: 'frps' | 'frpc', id: string, name: string) {
  const ok = await confirm({
    title: `重试删除 ${kind}「${name}」？`,
    content: '若上次移除失败，将重新向节点下发停止并移除指令；若仍有未结束的移除命令，将继续等待设备确认。',
    confirmText: '确认重试删除',
    danger: true,
  })
  if (!ok) return

  retryDeleteId.value = id
  retryDeleteError.value = null
  try {
    if (kind === 'frps') {
      await unwrap(api.DELETE('/frps/{id}', { params: { path: { id } } }))
    } else {
      await unwrap(api.DELETE('/frpc/{id}', { params: { path: { id } } }))
    }
    message.success(`已重新发起删除 ${kind}「${name}」`)
    emit('refresh')
  } catch (err) {
    retryDeleteError.value = err
  } finally {
    retryDeleteId.value = null
  }
}

function openDetachDialog() {
  detachError.value = null
  detachConfirmOpen.value = true
}

async function handleDetachNode() {
  if (!props.node) return
  detaching.value = true
  detachError.value = null
  try {
    await detachNodeApi(props.node.id, props.node.name)
    detachConfirmOpen.value = false
    message.success(`已对「${props.node.name}」解除管理，正在等待移除的实例已转为未记录实例`)
    await loadOrphans()
    emit('refresh')
  } catch (err) {
    detachError.value = formatDetachError(err)
    if (err instanceof ApiError && err.code === 'node_online') {
      emit('refresh')
    }
  } finally {
    detaching.value = false
  }
}

watch(
  [() => props.show, () => props.node?.id] as const,
  ([open, nodeId], prev) => {
    const [prevOpen, prevNodeId] = prev ?? [false, undefined]
    if (open === prevOpen && nodeId === prevNodeId) return
    events.value = []
    eventsError.value = null
    orphans.value = []
    orphansError.value = null
    profileError.value = null
    credError.value = null
    retryDeleteError.value = null
    detachError.value = null
    detachConfirmOpen.value = false
    if (open && nodeId && props.node) {
      openedProfile.value = { name: props.node.name, remark: props.node.remark }
      editForm.name = props.node.name
      editForm.remark = props.node.remark
      void Promise.all([loadEvents(), loadOrphans()])
    } else {
      eventsSeq += 1
      orphansSeq += 1
    }
  },
  { immediate: true },
)

watch(
  () => props.eventRefreshTick,
  () => {
    if (props.show && props.node?.id) {
      void Promise.all([loadEvents(), loadOrphans()])
    }
  },
)

async function saveProfile() {
  if (!props.node) return
  const nextName = editForm.name.trim()
  const nextRemark = editForm.remark.trim()
  if (!nextName) {
    profileError.value = new Error('节点名称不能为空')
    return
  }
  const body: Schemas['NodePatch'] = {}
  if (nextName !== openedProfile.value.name) body.name = nextName
  if (nextRemark !== openedProfile.value.remark) body.remark = nextRemark
  if (Object.keys(body).length === 0) {
    message.info('未修改任何节点信息')
    return
  }
  savingProfile.value = true
  profileError.value = null
  try {
    await unwrap(
      api.PATCH('/nodes/{id}', {
        params: { path: { id: props.node.id } },
        body,
      }),
    )
    openedProfile.value = {
      name: body.name ?? openedProfile.value.name,
      remark: body.remark ?? openedProfile.value.remark,
    }
    message.success('节点信息已更新')
    emit('refresh')
  } catch (err) {
    profileError.value = err
  } finally {
    savingProfile.value = false
  }
}

async function handleRotateCredential() {
  if (!props.node) return
  const ok = await confirm({
    title: '确认更换节点凭证？',
    content: `将通知「${props.node.name}」的 agent 生成新密钥并重连，新密钥生效后旧凭证自动作废。`,
    confirmText: '确认更换',
  })
  if (!ok) return

  credLoading.value = true
  credError.value = null
  try {
    await unwrap(
      api.POST('/nodes/{id}/credential/rotate', {
        params: { path: { id: props.node.id } },
      }),
    )
    message.success('已发起更换节点凭证，请等待 agent 重连完成')
    emit('refresh')
  } catch (err) {
    credError.value = err
  } finally {
    credLoading.value = false
  }
}

async function handleRevokeCredential() {
  if (!props.node) return
  const ok = await confirm({
    title: '确认吊销节点凭证？',
    content: `吊销「${props.node.name}」的凭证会立即断开 agent 并拒绝其重连。注意：设备上已运行的 frp 进程不会停止；如需彻底阻止，请同时更换对应 frps 的 token。`,
    confirmText: '确认吊销',
    danger: true,
  })
  if (!ok) return

  credLoading.value = true
  credError.value = null
  try {
    await unwrap(
      api.POST('/nodes/{id}/credential/revoke', {
        params: { path: { id: props.node.id } },
      }),
    )
    message.success('已吊销节点凭证')
    emit('refresh')
  } catch (err) {
    credError.value = err
  } finally {
    credLoading.value = false
  }
}
</script>

<template>
  <NDrawer
    :show="show"
    :width="drawerWidth"
    placement="right"
    :aria-label="node ? `设备详情：${node.name}` : '设备详情'"
    @update:show="(v) => emit('update:show', v)"
  >
    <NDrawerContent :title="node ? `设备详情：${node.name}` : '设备详情'" closable>
      <div v-if="node" class="drawer-stack">
        <NCard size="small" title="设备状态与信息">
          <dl class="detail-dl">
            <div class="detail-row">
              <dt>在线状态</dt>
              <dd><StatusBadge kind="online" :value="node.online" /></dd>
            </div>
            <div class="detail-row">
              <dt>凭证状态</dt>
              <dd><StatusBadge kind="credential" :value="node.credential_status" /></dd>
            </div>
            <div class="detail-row">
              <dt>用途</dt>
              <dd><NTag size="small" :bordered="false">{{ node.role }}</NTag></dd>
            </div>
            <div class="detail-row">
              <dt>主机名 / 平台</dt>
              <dd class="mono">{{ node.hostname || '—' }}（{{ node.os }}/{{ node.arch }}）</dd>
            </div>
            <div class="detail-row">
              <dt>Agent 版本</dt>
              <dd class="mono">{{ node.agent_version || '—' }}</dd>
            </div>
            <div class="detail-row">
              <dt>最近来源 IP</dt>
              <dd class="mono">{{ node.last_ip || '—' }}</dd>
            </div>
            <div class="detail-row">
              <dt>最近通信</dt>
              <dd :title="formatDateTime(node.last_seen_at)">
                {{ formatRelativeTime(node.last_seen_at) }}
              </dd>
            </div>
          </dl>

          <ErrorAlert :error="credError" class="mt-block" />

          <div class="cred-actions">
            <NButton
              size="small"
              secondary
              :loading="credLoading"
              :disabled="!node.online"
              @click="handleRotateCredential"
            >
              <template #icon>
                <NIcon :component="KeyRound" aria-hidden="true" />
              </template>
              更换凭证
            </NButton>
            <NButton
              size="small"
              secondary
              @click="emit('reEnroll', node)"
            >
              <template #icon>
                <NIcon :component="RefreshCw" aria-hidden="true" />
              </template>
              生成重新接入码
            </NButton>
            <NButton
              size="small"
              type="error"
              secondary
              :loading="credLoading"
              :disabled="node.credential_status === 'revoked'"
              @click="handleRevokeCredential"
            >
              <template #icon>
                <NIcon :component="ShieldOff" aria-hidden="true" />
              </template>
              吊销凭证
            </NButton>
          </div>
        </NCard>

        <NCard size="small" title="名称与备注">
          <ErrorAlert :error="profileError" />
          <NForm label-placement="top" :disabled="savingProfile" @submit.prevent="saveProfile">
            <NFormItem label="显示名称" required :label-props="{ for: 'device-detail-name' }">
              <NInput
                v-model:value="editForm.name"
                maxlength="64"
                placeholder="输入设备显示名称"
                :input-props="{ id: 'device-detail-name' }"
              />
            </NFormItem>
            <NFormItem label="备注" :label-props="{ for: 'device-detail-remark' }">
              <NInput
                v-model:value="editForm.remark"
                type="textarea"
                :autosize="{ minRows: 2, maxRows: 4 }"
                maxlength="500"
                placeholder="可选备注信息"
                :input-props="{ id: 'device-detail-remark' }"
              />
            </NFormItem>
            <NSpace justify="end">
              <NButton type="primary" size="small" :loading="savingProfile" @click="saveProfile">
                保存名称与备注
              </NButton>
            </NSpace>
          </NForm>
        </NCard>

        <NCard
          v-if="node.role === 'frpc' || node.role === 'hybrid'"
          size="small"
          title="已连接的 frps（frpc 实例）"
        >
          <template #header-extra>
            <NButton size="small" type="primary" secondary @click="emit('connectFrps', node)">
              <template #icon>
                <NIcon :component="Link2" aria-hidden="true" />
              </template>
              连接 frps
            </NButton>
          </template>
          <EmptyState
            v-if="nodeFrpcList.length === 0"
            title="尚未连接任何 frps"
            description="点击右上角「连接 frps」，即可在这台设备上新建隧道。"
            compact
          />
          <div v-else class="frpc-mini-list">
            <div v-for="c in nodeFrpcList" :key="c.id" class="frpc-mini-item">
              <div class="frpc-mini-top">
                <div class="frpc-mini-title">
                  <strong>{{ c.name }}</strong>
                  <span class="mono muted">→ {{ c.frps_name }}（{{ c.transport_protocol }}）</span>
                </div>
                <div class="frpc-mini-badges">
                  <StatusBadge kind="instance" :value="c.instance.state" />
                  <StatusBadge
                    kind="sync"
                    :sync="c.instance.sync"
                    :node-online="node.online"
                  />
                  <NTag v-if="c.instance.deleting" size="small" type="warning" :bordered="false">
                    等待节点移除
                  </NTag>
                </div>
              </div>
              <div class="frpc-mini-bottom">
                <span class="mono muted">隧道 {{ c.tunnel_count }} 条</span>
                <NSpace size="small">
                  <NButton
                    v-if="c.instance.deleting"
                    size="small"
                    type="warning"
                    secondary
                    :loading="retryDeleteId === c.id"
                    @click="handleRetryDeleteInstance('frpc', c.id, c.name)"
                  >
                    <template #icon><NIcon :component="RotateCw" aria-hidden="true" /></template>
                    重试删除
                  </NButton>
                  <NButton size="small" secondary @click="emit('inspectFrpc', c)">查看详情</NButton>
                </NSpace>
              </div>
              <NAlert
                v-if="c.instance.deleting"
                :type="formatDeletingWait(c.instance.deleting_at, nowTick).timedOut ? 'warning' : 'info'"
                class="deleting-mini-alert"
                :title="`正在等待移除（${formatDeletingWait(c.instance.deleting_at, nowTick).elapsedText}）`"
              >
                <span v-if="formatDeletingWait(c.instance.deleting_at, nowTick).timedOut">
                  设备尚未确认，frp 可能仍在运行。若设备永久失联，可在下方危险操作区执行「解除管理」。
                </span>
                <span v-else>等待节点确认停止进程并清理配置文件。</span>
                <div v-if="c.instance.last_error" class="mono muted">
                  最近错误：{{ c.instance.last_error }}
                </div>
              </NAlert>
              <NAlert
                v-else-if="c.instance.sync.status === 'pending' && c.instance.sync.error"
                type="info"
                class="deleting-mini-alert"
                title="等待下发"
              >
                {{ c.instance.sync.error }}
              </NAlert>
            </div>
          </div>
          <ErrorAlert :error="retryDeleteError" class="mt-block" />
        </NCard>

        <NCard v-if="nodeFrpsList.length > 0" size="small" title="服务端实例（frps）">
          <div class="frpc-mini-list">
            <div v-for="s in nodeFrpsList" :key="s.id" class="frpc-mini-item">
              <div class="frpc-mini-top">
                <div class="frpc-mini-title">
                  <strong>{{ s.name ?? s.id }}</strong>
                  <span class="mono muted">{{ s.public_host }}:{{ s.bind_port }}</span>
                </div>
                <div class="frpc-mini-badges">
                  <StatusBadge kind="instance" :value="s.instance.state" />
                  <StatusBadge
                    kind="sync"
                    :sync="s.instance.sync"
                    :node-online="node.online"
                  />
                  <NTag v-if="s.instance.deleting" size="small" type="warning" :bordered="false">
                    等待节点移除
                  </NTag>
                </div>
              </div>
              <div v-if="s.instance.deleting" class="frpc-mini-bottom">
                <div class="muted">
                  <div>
                    {{ formatDeletingWait(s.instance.deleting_at, nowTick).elapsedText }}
                    <template v-if="formatDeletingWait(s.instance.deleting_at, nowTick).timedOut">
                      · 设备尚未确认，frp 可能仍在运行
                    </template>
                  </div>
                  <div v-if="s.instance.last_error" class="mono">
                    最近错误：{{ s.instance.last_error }}
                  </div>
                </div>
                <NButton
                  size="small"
                  type="warning"
                  secondary
                  :loading="retryDeleteId === s.id"
                  @click="handleRetryDeleteInstance('frps', s.id, s.name ?? s.id)"
                >
                  <template #icon><NIcon :component="RotateCw" aria-hidden="true" /></template>
                  重试删除
                </NButton>
              </div>
              <NAlert
                v-else-if="s.instance.sync.status === 'pending' && s.instance.sync.error"
                type="info"
                class="deleting-mini-alert"
                title="等待下发"
              >
                {{ s.instance.sync.error }}
              </NAlert>
            </div>
          </div>
        </NCard>

        <NCard size="small" title="未记录的实例">
          <template #header-extra>
            <NButton size="small" quaternary :loading="orphansLoading" @click="loadOrphans">
              刷新
            </NButton>
          </template>
          <ErrorAlert :error="orphansError" />
          <NSpin :show="orphansLoading">
            <EmptyState
              v-if="!orphansLoading && !orphansError && orphans.length === 0"
              title="无未记录的实例"
              description="节点上所有 frp 实例均与面板记录一致。"
              compact
            />
            <div v-else-if="orphans.length > 0" class="orphan-stack">
              <NAlert type="warning" title="这些实例尚未被面板记录">
                节点上存在但面板数据库没有记录的 frp 实例（常见于恢复旧备份之后）。它们会继续运行，不会被自动删除。
              </NAlert>
              <div v-for="o in orphans" :key="o.instance_id" class="orphan-item">
                <div class="orphan-top">
                  <div class="orphan-title">
                    <NTag size="small" :bordered="false">{{ o.kind }}</NTag>
                    <strong v-if="o.name.trim()">{{ o.name.trim() }}</strong>
                    <span class="mono orphan-id">{{ o.instance_id }}</span>
                  </div>
                  <div class="orphan-badges">
                    <StatusBadge kind="instance" :value="o.state" />
                    <NTag v-if="o.detached_at" size="small" type="info" :bordered="false">
                      已解除管理
                    </NTag>
                    <NTag v-if="o.removing" size="small" type="warning" :bordered="false">
                      移除中
                    </NTag>
                  </div>
                </div>
                <div v-if="o.detached_at" class="orphan-detached-note">
                  已于 {{ formatRelativeTime(o.detached_at) }} 解除管理，设备尚未重新接入（设备上的 frp 可能仍在运行）；需用注册码重新接入设备后才能确认移除。
                </div>
                <div class="orphan-meta">
                  <span class="mono muted">
                    版本：{{ o.version || '未知' }} · 最近发现：{{ formatRelativeTime(o.last_seen_at) }}
                  </span>
                  <NButton
                    size="small"
                    type="error"
                    secondary
                    :disabled="o.removing || Boolean(o.detached_at)"
                    :loading="removingOrphanId === o.instance_id"
                    @click="handleRemoveOrphan(o)"
                  >
                    <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
                    {{
                      o.detached_at
                        ? '等待重新接入'
                        : o.removing
                          ? '等待节点移除'
                          : '确认移除'
                    }}
                  </NButton>
                </div>
              </div>
            </div>
          </NSpin>
        </NCard>

        <NCard
          v-if="canDetachNode"
          size="small"
          title="危险操作"
          class="danger-card"
        >
          <div class="danger-zone-stack">
            <NAlert type="warning" title="设备离线且存在尚未结束的移除操作，可执行「解除管理」">
              <ul class="danger-notes">
                <li><strong>不会停止设备上正在运行的 frp 进程</strong>，也不代表设备本地已完成清理。</li>
                <li><strong>请务必更换相关 frps 的 token</strong>，否则该设备上的 frpc 仍能继续连接到服务端。</li>
                <li>将吊销节点凭证、作废未执行命令，并把以下正在删除/移除中的实例转为「未记录的实例」；<strong>设备重新接入后，遗留实例需要手动确认才会移除</strong>。</li>
              </ul>
            </NAlert>
            <div class="deleting-summary">
              <div v-for="item in deletingInstances" :key="item.id" class="deleting-summary-row">
                <span>
                  <NTag size="small" :bordered="false">{{ item.kind }}</NTag>
                  <strong>{{ item.name }}</strong>
                  <span class="mono muted">（{{ item.instance.id }}）</span>
                </span>
                <span class="muted">
                  {{ formatDeletingWait(item.instance.deleting_at, nowTick).elapsedText }}
                  <template v-if="formatDeletingWait(item.instance.deleting_at, nowTick).timedOut">
                    · 设备尚未确认，frp 可能仍在运行
                  </template>
                </span>
              </div>
              <div v-for="o in removingOrphans" :key="o.instance_id" class="deleting-summary-row">
                <span>
                  <NTag size="small" :bordered="false">{{ o.kind }}</NTag>
                  <strong>{{ o.name.trim() || o.instance_id }}</strong>
                  <span class="mono muted">（未记录实例移除中）</span>
                </span>
                <span class="muted">等待设备确认</span>
              </div>
              <div v-for="s in cascadeDetachFrps" :key="`cascade-${s.id}`" class="deleting-summary-row">
                <span>
                  <NTag size="small" type="warning" :bordered="false">frps · 将一并解除</NTag>
                  <strong>{{ s.name || s.id }}</strong>
                  <span class="mono muted">（{{ s.instance.id }}）</span>
                </span>
                <span class="muted">可能仍在设备上运行</span>
              </div>
            </div>
            <div>
              <NButton type="error" secondary @click="openDetachDialog">
                <template #icon>
                  <NIcon :component="AlertTriangle" aria-hidden="true" />
                </template>
                解除管理
              </NButton>
            </div>
          </div>
        </NCard>

        <NCard size="small" title="最近节点事件">
          <template #header-extra>
            <NButton size="small" quaternary :loading="eventsLoading" @click="loadEvents">
              刷新
            </NButton>
          </template>
          <ErrorAlert :error="eventsError" />
          <NSpin :show="eventsLoading">
            <EmptyState v-if="!eventsLoading && events.length === 0" title="暂无事件" compact />
            <div v-else class="event-list">
              <div v-for="ev in events" :key="ev.id" class="event-item">
                <div class="event-head">
                  <div class="event-left">
                    <StatusBadge kind="level" :value="ev.level" />
                    <span class="mono muted">{{ ev.type }}</span>
                  </div>
                  <span class="muted">{{ formatRelativeTime(ev.occurred_at) }}</span>
                </div>
                <p class="event-msg">{{ ev.message }}</p>
              </div>
            </div>
          </NSpin>
        </NCard>
      </div>
    </NDrawerContent>
  </NDrawer>

  <ConfirmDialog
    :show="detachConfirmOpen"
    :title="`确认解除对设备「${node?.name ?? ''}」的管理？`"
    confirm-text="确认解除管理"
    danger
    :loading="detaching"
    :error="detachError"
    :require-input="node?.name"
    :require-input-hint="`请输入设备名称「${node?.name ?? ''}」以确认解除管理：`"
    @update:show="(v) => !v && (detachConfirmOpen = false)"
    @confirm="handleDetachNode"
  >
    <ul class="danger-notes">
      <li>此操作<strong>不会停止设备上的 frp</strong>，也不代表设备已被清理；</li>
      <li>请随后<strong>更换相关 frps 的 token</strong>，否则该设备上的 frpc 仍能继续连接；</li>
      <li>正在删除的实例将转为「未记录的实例」，设备以后重新接入时仍需管理员手动确认才会移除；</li>
      <li v-if="!instancesKnown">
        若本节点上仍有尚未删除的 frps 且其所有 frpc 都在本设备并正等待删除，解除管理会将其一并解除；<strong>它们可能仍在设备上运行</strong>，设备重新接入后同样需要手动确认移除。
      </li>
      <li v-else-if="cascadeDetachFrps.length > 0">
        以下尚未删除的 frps 因全部关联 frpc 都在本设备且正等待删除，将被一并解除管理：
        <strong>{{ cascadeDetachFrps.map((s) => s.name || s.id).join('、') }}</strong>
        （<strong>它们可能仍在设备上运行</strong>，设备重新接入后需手动确认才会移除）。
      </li>
    </ul>
  </ConfirmDialog>
</template>

<style scoped>
.drawer-stack {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.detail-dl {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.detail-row {
  display: flex;
  justify-content: space-between;
  align-items: baseline;
  gap: 12px;
  font-size: 13px;
  padding-bottom: 6px;
  border-bottom: 1px solid var(--zfrp-border);
}

.detail-row:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.detail-row dt {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.detail-row dd {
  margin: 0;
  text-align: right;
  overflow-wrap: anywhere;
}

.mt-block {
  margin-top: 10px;
}

.cred-actions {
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid var(--zfrp-border);
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.muted {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

.frpc-mini-list,
.event-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.frpc-mini-item,
.event-item {
  padding-bottom: 10px;
  border-bottom: 1px solid var(--zfrp-border);
}

.frpc-mini-item:last-child,
.event-item:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.frpc-mini-top,
.frpc-mini-bottom,
.event-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 10px;
}

.frpc-mini-title {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 6px;
}

.frpc-mini-badges,
.event-left {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.frpc-mini-bottom {
  margin-top: 6px;
}

.orphan-stack {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.orphan-item {
  padding-bottom: 10px;
  border-bottom: 1px solid var(--zfrp-border);
}

.orphan-item:last-child {
  padding-bottom: 0;
  border-bottom: none;
}

.orphan-top,
.orphan-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 6px 10px;
}

.orphan-title,
.orphan-badges {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  min-width: 0;
}

.orphan-id {
  font-size: 12.5px;
  font-weight: 600;
  overflow-wrap: anywhere;
}

.orphan-meta {
  margin-top: 6px;
}

.orphan-detached-note {
  margin-top: 6px;
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
  line-height: 1.5;
}

.deleting-mini-alert {
  margin-top: 8px;
}

.danger-card {
  border-color: var(--n-color-target, rgba(208, 48, 80, 0.35));
}

.danger-zone-stack {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.danger-notes {
  margin: 0;
  padding-left: 18px;
  font-size: 13px;
  line-height: 1.6;
}

.deleting-summary {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.deleting-summary-row {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 6px 12px;
  font-size: 13px;
}

.event-msg {
  margin: 4px 0 0;
  font-size: 13px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}
</style>
