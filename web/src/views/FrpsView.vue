<script setup lang="ts">
import { ArrowRight, Edit3, Eye, Plus, RefreshCw, Trash2, Upload } from 'lucide-vue-next'
import { NAlert, NButton, NIcon, NSpace, NTag, useMessage, type DataTableColumns } from 'naive-ui'
import { computed, h, onMounted, onUnmounted, ref, watch } from 'vue'
import { onBeforeRouteLeave, useRoute, useRouter } from 'vue-router'
import { api, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { useMissingSyncNodeOnline } from '@/composables/useMissingSyncNodeOnline'
import {
  ConfirmDialog,
  CopyButton,
  EmptyState,
  ErrorAlert,
  PageHeader,
  ResponsiveTable,
  StatusBadge,
} from '@/components'
import { useConfirm } from '@/composables/useConfirm'
import { useSessionStore } from '@/stores/session'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import { createCoalescedScheduler, createVersionedChannel } from '@/utils/requestGuard'
import type ImportConfigDrawerType from './import/ImportConfigDrawer.vue'
import { formatDeletingWait } from './devices/instanceMeta'

const FrpsDetailDrawer = defineRetryableAsyncComponent(() => import('./frps/FrpsDetailDrawer.vue'), {
  overlay: true,
  label: '服务端详情',
})
const FrpsFormModal = defineRetryableAsyncComponent(() => import('./frps/FrpsFormModal.vue'), {
  overlay: true,
  label: '服务端配置表单',
})
const ImportConfigDrawer = defineRetryableAsyncComponent(
  () => import('./import/ImportConfigDrawer.vue'),
  { overlay: true, label: '导入现有配置' },
)

type Frps = Schemas['Frps']
type NodeItem = Schemas['Node']

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const message = useMessage()
const confirm = useConfirm()

const loading = ref(false)
const loadError = ref<unknown>(null)
const items = ref<Frps[]>([])
const nodes = ref<NodeItem[]>([])

const nowTick = ref(Date.now())
let waitTicker: ReturnType<typeof setInterval> | null = null

const formOpen = ref(false)
const formLoaded = ref(false)
const editingFrps = ref<Frps | null>(null)

const detailOpen = ref(false)
const detailLoaded = ref(false)
const selectedFrpsId = ref<string | null>(null)

const deleteTarget = ref<Frps | null>(null)
const deleting = ref(false)
const deleteError = ref<unknown>(null)

const nextStepFrps = ref<Frps | null>(null)

const importDrawerOpen = ref(false)
const importDrawerLoaded = ref(false)
const importDrawerRef = ref<InstanceType<typeof ImportConfigDrawerType> | null>(null)

const frpsChannel = createVersionedChannel()
const nodesChannel = createVersionedChannel()
const topicScheduler = createCoalescedScheduler((topics) => {
  if (topics.has('*')) {
    void loadAll()
    return
  }
  if (topics.has('instance.changed') || topics.has('revision.changed')) {
    void loadFrpsOnly()
  }
  if (topics.has('node.changed')) {
    void loadNodesOnly()
  }
})

onBeforeRouteLeave(() => {
  if (session.status === 'anonymous') return true
  const guardMsg = importDrawerRef.value?.getLeaveGuardMessage()
  if (guardMsg && !window.confirm(guardMsg)) {
    return false
  }
})

const nodeMap = computed(() => {
  const map = new Map<string, NodeItem>()
  for (const n of nodes.value) {
    map.set(n.id, n)
  }
  return map
})
const nodeOnlineMap = computed(() => new Map(nodes.value.map((node) => [node.id, node.online])))
const getSyncNodeOnline = useMissingSyncNodeOnline(
  () => nodeOnlineMap.value,
  () => items.value.map((item) => ({ nodeId: item.node_id, sync: item.instance.sync })),
)


const selectedFrps = computed(
  () => items.value.find((item) => item.id === selectedFrpsId.value) ?? null,
)

function getNodeInfo(frps: Frps): { name: string; online: boolean | null } {
  const n = nodeMap.value.get(frps.node_id)
  return {
    name: n?.name ?? frps.instance.node_name,
    online: n ? n.online : null,
  }
}

function formatPortsSummary(frps: Frps): string {
  const parts: string[] = [`主:${frps.bind_port}`]
  if (frps.vhost_http_port) parts.push(`HTTP:${frps.vhost_http_port}`)
  if (frps.vhost_https_port) parts.push(`HTTPS:${frps.vhost_https_port}`)
  if (frps.tcpmux_connect_port) parts.push(`MUX:${frps.tcpmux_connect_port}`)
  return parts.join(' · ')
}

async function loadFrpsOnly() {
  const token = frpsChannel.begin()
  if (token < 0) return
  loading.value = true
  loadError.value = null
  try {
    const frpsRes = await unwrap(api.GET('/frps'))
    if (!frpsChannel.isCurrent(token)) return
    items.value = frpsRes.items
  } catch (err) {
    if (!frpsChannel.isCurrent(token)) return
    loadError.value = err
  } finally {
    if (frpsChannel.isCurrent(token)) loading.value = false
  }
}

async function loadNodesOnly() {
  const token = nodesChannel.begin()
  if (token < 0) return
  try {
    const nodesRes = await unwrap(api.GET('/nodes', { params: { query: { page: 1, page_size: 100 } } }))
    if (!nodesChannel.isCurrent(token)) return
    nodes.value = nodesRes.items
  } catch {
    // 节点状态刷新失败不阻塞服务端主列表
  }
}

async function loadAll() {
  // 并行调用两个独立加载器，互不作废各自序号
  await Promise.all([loadFrpsOnly(), loadNodesOnly()])
}

function scheduleTopicRefresh(topic: string) {
  topicScheduler.schedule(topic)
}

function openCreate() {
  formLoaded.value = true
  editingFrps.value = null
  formOpen.value = true
}

function openEdit(frps: Frps) {
  formLoaded.value = true
  editingFrps.value = frps
  formOpen.value = true
}

function openDetail(frps: Frps) {
  detailLoaded.value = true
  selectedFrpsId.value = frps.id
  detailOpen.value = true
}

function openImportDrawer() {
  importDrawerLoaded.value = true
  importDrawerOpen.value = true
}

function openDelete(frps: Frps) {
  deleteTarget.value = frps
  deleteError.value = null
}

async function confirmDelete() {
  if (!deleteTarget.value) return
  deleting.value = true
  deleteError.value = null
  try {
    await unwrap(
      api.DELETE('/frps/{id}', {
        params: { path: { id: deleteTarget.value.id } },
      }),
    )
    message.success(`已受理删除服务端「${deleteTarget.value.name}」`)
    if (selectedFrpsId.value === deleteTarget.value.id) {
      detailOpen.value = false
      selectedFrpsId.value = null
    }
    deleteTarget.value = null
    await loadAll()
  } catch (err) {
    deleteError.value = err
  } finally {
    deleting.value = false
  }
}

async function handleRedeploy(frps: Frps) {
  const ok = await confirm({
    title: '确认重新下发配置并重启 frps？',
    content: `重新下发会生成新修订并重启「${frps.name}」，当前关联的 ${frps.frpc_count} 个客户端与 ${frps.tunnel_count} 条隧道将短暂中断。确认继续？`,
    confirmText: '确认重新下发',
  })
  if (!ok) return

  try {
    await unwrap(
      api.POST('/instances/{id}/redeploy', {
        params: { path: { id: frps.instance.id } },
      }),
    )
    message.success(`已重新下发「${frps.name}」配置`)
    await loadAll()
  } catch (err) {
    message.error(err instanceof Error ? err.message : '重新下发失败')
  }
}

function handleSaved(saved: Frps, created: boolean, restarted = true) {
  if (created) {
    message.success(`已创建服务端「${saved.name}」并排队下发`)
    nextStepFrps.value = saved
  } else if (restarted) {
    message.success(`已更新「${saved.name}」，正在重启生效`)
  } else {
    message.success(`已更新服务端名称为「${saved.name}」`)
  }
  void loadAll()
}

function goConnectDevice(frps: Frps) {
  void router.push({ name: 'devices', query: { action: 'connect', frps_id: frps.id } })
}

const columns = computed<DataTableColumns<Frps>>(() => [
  {
    title: '名称 / 节点',
    key: 'name',
    minWidth: 180,
    render: (row) => {
      const node = getNodeInfo(row)
      return h('div', { class: 'cell-stack' }, [
        h('span', { class: 'cell-primary' }, row.name),
        h('div', { class: 'cell-sub-row' }, [
          h('span', { class: 'cell-sub' }, node.name),
          node.online !== null
            ? h(StatusBadge, { kind: 'online', value: node.online, size: 'small' })
            : null,
        ]),
      ])
    },
  },
  {
    title: '公网地址与端口',
    key: 'public_host',
    minWidth: 220,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('div', { class: 'cell-inline' }, [
          h('span', { class: 'mono' }, `${row.public_host}:${row.bind_port}`),
          h(CopyButton, {
            text: `${row.public_host}:${row.bind_port}`,
            iconOnly: true,
            quaternary: true,
            size: 'tiny',
          }),
        ]),
        h('span', { class: 'cell-sub mono' }, formatPortsSummary(row)),
      ]),
  },
  {
    title: '子域名 / 端口范围',
    key: 'subdomain_host',
    minWidth: 180,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('span', { class: 'mono' }, row.subdomain_host || '未设置子域名'),
        h(
          'span',
          { class: 'cell-sub mono' },
          (row.allow_ports?.length ?? 0) > 0
            ? `允许：${(row.allow_ports ?? []).map((p) => `${p.start}-${p.end}`).join(', ')}`
            : '允许端口：不限制',
        ),
      ]),
  },
  {
    title: '连接 / 隧道',
    key: 'counts',
    width: 120,
    render: (row) =>
      h('span', { class: 'mono' }, `${row.frpc_count} 设备 / ${row.tunnel_count} 隧道`),
  },
  {
    title: '进程与下发状态',
    key: 'status',
    minWidth: 230,
    render: (row) => {
      const deletingInfo = row.instance.deleting
        ? formatDeletingWait(row.instance.deleting_at, nowTick.value)
        : null
      return h('div', { class: 'cell-stack' }, [
        h('div', { class: 'cell-badges' }, [
          h(StatusBadge, { kind: 'instance', value: row.instance.state }),
          h(StatusBadge, {
            kind: 'sync',
            sync: row.instance.sync,
            nodeOnline: getSyncNodeOnline(row.node_id),
          }),
          row.instance.deleting
            ? h(NTag, { size: 'small', type: 'warning', bordered: false }, () => '等待节点移除')
            : null,
        ]),
        deletingInfo
          ? h(
              'span',
              { class: deletingInfo.timedOut ? 'cell-error-text' : 'cell-sub' },
              deletingInfo.timedOut
                ? `${deletingInfo.elapsedText} · 设备尚未确认，frp 可能仍在运行`
                : deletingInfo.elapsedText,
            )
          : row.instance.sync.status === 'failed' && row.instance.sync.error
            ? h('span', { class: 'cell-error-text' }, row.instance.sync.error)
            : row.instance.sync.status === 'pending' && row.instance.sync.error
              ? h('span', { class: 'cell-wait-text' }, `等待原因：${row.instance.sync.error}`)
              : h(
                  'span',
                  { class: 'cell-sub mono' },
                  `修订 #${row.instance.sync.applied_revision}/${row.instance.sync.latest_revision}`,
                ),
        deletingInfo && row.instance.last_error
          ? h('span', { class: 'cell-error-text' }, `最近错误：${row.instance.last_error}`)
          : null,
      ])
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 240,
    render: (row) =>
      h(NSpace, { size: 6, wrap: true }, () => [
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              openDetail(row)
            },
          },
          { default: () => '详情' },
        ),
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            disabled: Boolean(row.instance.deleting),
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              openEdit(row)
            },
          },
          { default: () => '编辑' },
        ),
        row.instance.sync.status === 'failed' && !row.instance.deleting
          ? h(
              NButton,
              {
                size: 'small',
                type: 'warning',
                secondary: true,
                onClick: (e: MouseEvent) => {
                  e.stopPropagation()
                  void handleRedeploy(row)
                },
              },
              { default: () => '重试下发' },
            )
          : null,
        h(
          NButton,
          {
            size: 'small',
            type: row.instance.deleting ? 'warning' : 'error',
            secondary: Boolean(row.instance.deleting),
            quaternary: !row.instance.deleting,
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              openDelete(row)
            },
          },
          { default: () => (row.instance.deleting ? '重试删除' : '删除') },
        ),
      ]),
  },
])

watch(
  () => route.query.action,
  (action) => {
    if (action === 'create') {
      openCreate()
      const { action: _ignored, ...rest } = route.query
      void router.replace({ query: rest })
    }
  },
  { immediate: true },
)

useRealtimeSubscription(['instance.changed', 'revision.changed', 'node.changed'], {
  onEvent: (ev) => {
    scheduleTopicRefresh(ev.topic)
  },
  onResync: () => {
    scheduleTopicRefresh('*')
  },
})

onMounted(() => {
  void loadAll()
  waitTicker = setInterval(() => {
    nowTick.value = Date.now()
  }, 30000)
})

onUnmounted(() => {
  topicScheduler.dispose()
  frpsChannel.dispose()
  nodesChannel.dispose()
  importDrawerRef.value?.clearSecrets()
  if (waitTicker !== null) {
    clearInterval(waitTicker)
    waitTicker = null
  }
})
</script>

<template>
  <div class="frps-page">
    <PageHeader
      title="服务端（frps）"
      subtitle="管理公网节点上的 frps 实例、端口范围与配置下发状态"
    >
      <template #actions>
        <NButton secondary :loading="loading" @click="loadAll">
          <template #icon>
            <NIcon :component="RefreshCw" aria-hidden="true" />
          </template>
          刷新
        </NButton>
        <NButton secondary @click="openImportDrawer">
          <template #icon>
            <NIcon :component="Upload" aria-hidden="true" />
          </template>
          导入现有配置
        </NButton>
        <NButton type="primary" @click="openCreate">
          <template #icon>
            <NIcon :component="Plus" aria-hidden="true" />
          </template>
          新建 frps
        </NButton>
      </template>
    </PageHeader>

    <NAlert
      v-if="nextStepFrps"
      type="success"
      title="服务端已创建，下一步：连接内网设备"
      closable
      @close="nextStepFrps = null"
    >
      <div class="next-banner">
        <span>
          服务端「{{ nextStepFrps.name }}」已保存并开始下发。现在可以前往「设备」页面，为内网设备创建到这台
          frps 的连接。
        </span>
        <NButton size="small" type="primary" @click="goConnectDevice(nextStepFrps)">
          去连接设备
          <template #icon>
            <NIcon :component="ArrowRight" aria-hidden="true" />
          </template>
        </NButton>
      </div>
    </NAlert>

    <ErrorAlert :error="loadError" retryable @retry="loadAll" />

    <ResponsiveTable
      :columns="columns"
      :data="items"
      :row-key="(row) => row.id"
      :loading="loading"
      :scroll-x="1040"
      empty-title="暂无 frps 服务端"
      empty-description="先接入一台公网节点（角色为 frps 或 hybrid），再在此新建 frps 实例。"
      @row-click="openDetail"
    >
      <template #empty>
        <EmptyState
          title="暂无 frps 服务端"
          description="先在「设备」页面接入一台公网节点，再新建 frps 服务端。"
        >
          <template #actions>
            <NButton type="primary" @click="openCreate">新建 frps</NButton>
            <NButton secondary @click="router.push({ name: 'devices', query: { action: 'enroll' } })">
              接入节点
            </NButton>
          </template>
        </EmptyState>
      </template>

      <template #card="{ item }">
        <div class="mobile-frps-card">
          <div class="mobile-card-head">
            <div class="mobile-card-title-wrap">
              <strong class="mobile-card-title">{{ item.name }}</strong>
              <span class="cell-sub">{{ getNodeInfo(item).name }}</span>
            </div>
            <div class="cell-badges">
              <StatusBadge kind="instance" :value="item.instance.state" />
              <StatusBadge
                kind="sync"
                :sync="item.instance.sync"
                :node-online="getSyncNodeOnline(item.node_id)"
              />
              <NTag v-if="item.instance.deleting" size="small" type="warning" :bordered="false">
                等待节点移除
              </NTag>
            </div>
          </div>

          <dl class="mobile-dl">
            <div class="mobile-dl-row">
              <dt>公网入口</dt>
              <dd class="mono">{{ item.public_host }}:{{ item.bind_port }}</dd>
            </div>
            <div class="mobile-dl-row">
              <dt>端口摘要</dt>
              <dd class="mono">{{ formatPortsSummary(item) }}</dd>
            </div>
            <div class="mobile-dl-row">
              <dt>子域名根</dt>
              <dd class="mono">{{ item.subdomain_host || '未设置' }}</dd>
            </div>
            <div class="mobile-dl-row">
              <dt>关联数</dt>
              <dd class="mono">{{ item.frpc_count }} 设备 / {{ item.tunnel_count }} 隧道</dd>
            </div>
          </dl>

          <NAlert
            v-if="item.instance.deleting"
            :type="formatDeletingWait(item.instance.deleting_at, nowTick).timedOut ? 'warning' : 'info'"
            class="mobile-sync-err"
            :title="`正在等待移除（${formatDeletingWait(item.instance.deleting_at, nowTick).elapsedText}）`"
          >
            <span v-if="formatDeletingWait(item.instance.deleting_at, nowTick).timedOut">
              设备尚未确认，frp 可能仍在运行。若设备永久失联，可在「设备」详情执行「解除管理」。
            </span>
            <span v-else>等待节点确认停止并删除实例。</span>
            <div v-if="item.instance.last_error" class="cell-error-text">
              最近错误：{{ item.instance.last_error }}
            </div>
          </NAlert>
          <NAlert
            v-if="item.instance.sync.status === 'failed'"
            type="error"
            class="mobile-sync-err"
            :title="item.instance.sync.error || '配置下发失败'"
          >
            设备仍运行修订 #{{ item.instance.sync.applied_revision }}，可点击详情查看原因或重新下发。
          </NAlert>
          <NAlert
            v-else-if="item.instance.sync.status === 'pending' && item.instance.sync.error"
            type="info"
            class="mobile-sync-err"
            title="等待下发"
          >
            {{ item.instance.sync.error }}
          </NAlert>
        </div>
      </template>

      <template #card-actions="{ item }">
        <NButton size="small" secondary @click="openDetail(item)">
          <template #icon>
            <NIcon :component="Eye" aria-hidden="true" />
          </template>
          详情
        </NButton>
        <NButton size="small" secondary :disabled="Boolean(item.instance.deleting)" @click="openEdit(item)">
          <template #icon>
            <NIcon :component="Edit3" aria-hidden="true" />
          </template>
          编辑
        </NButton>
        <NButton
          v-if="item.instance.sync.status === 'failed' && !item.instance.deleting"
          size="small"
          type="warning"
          secondary
          @click="handleRedeploy(item)"
        >
          重试下发
        </NButton>
        <NButton
          size="small"
          :type="item.instance.deleting ? 'warning' : 'error'"
          :secondary="Boolean(item.instance.deleting)"
          :quaternary="!item.instance.deleting"
          @click="openDelete(item)"
        >
          <template #icon>
            <NIcon :component="Trash2" aria-hidden="true" />
          </template>
          {{ item.instance.deleting ? '重试删除' : '删除' }}
        </NButton>
      </template>
    </ResponsiveTable>

    <FrpsFormModal
      v-if="formLoaded || formOpen"
      v-model:show="formOpen"
      :editing="editingFrps"
      @saved="handleSaved"
    />

    <FrpsDetailDrawer
      v-if="detailLoaded || detailOpen"
      v-model:show="detailOpen"
      :frps="selectedFrps"
      :node-name="selectedFrps ? getNodeInfo(selectedFrps).name : ''"
      :node-online="selectedFrps ? getSyncNodeOnline(selectedFrps.node_id) : null"
      @refresh="loadAll"
    />

    <ConfirmDialog
      :show="deleteTarget !== null"
      :title="
        deleteTarget?.instance.deleting
          ? `重试删除服务端「${deleteTarget?.name ?? ''}」？`
          : `确认删除服务端「${deleteTarget?.name ?? ''}」？`
      "
      :description="
        deleteTarget
          ? deleteTarget.instance.deleting
            ? '该实例正在等待节点确认移除。上次移除失败时会重新下发移除命令；若仍有未结束的命令，将继续等待设备确认。若设备永久离线，可在「设备」详情执行「解除管理」。'
            : `删除后将通知节点移除该 frps 实例。若仍有 frpc 连接到它（当前 ${deleteTarget.frpc_count} 台），删除会被拒绝。`
          : ''
      "
      :confirm-text="deleteTarget?.instance.deleting ? '确认重试删除' : '确认删除'"
      danger
      :loading="deleting"
      :error="deleteError"
      @update:show="(v) => !v && (deleteTarget = null)"
      @confirm="confirmDelete"
    />

    <ImportConfigDrawer
      v-if="importDrawerLoaded || importDrawerOpen"
      ref="importDrawerRef"
      v-model:show="importDrawerOpen"
      default-entry="frps"
      @imported="loadAll"
    />
  </div>
</template>

<style scoped>
.frps-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.next-banner {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

:deep(.cell-stack) {
  display: flex;
  flex-direction: column;
  gap: 3px;
}

:deep(.cell-primary) {
  font-weight: 600;
  color: var(--zfrp-text);
}

:deep(.cell-sub-row),
:deep(.cell-inline),
:deep(.cell-badges) {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

:deep(.cell-sub) {
  font-size: 12px;
  color: var(--zfrp-text-muted);
}

:deep(.cell-error-text) {
  font-size: 12px;
  color: var(--zfrp-danger);
  overflow-wrap: anywhere;
}

:deep(.cell-wait-text) {
  font-size: 12px;
  color: var(--zfrp-text-muted);
  overflow-wrap: anywhere;
}

.mobile-frps-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.mobile-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px;
}

.mobile-card-title-wrap {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.mobile-card-title {
  font-size: 15px;
  overflow-wrap: anywhere;
}

.mobile-dl {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.mobile-dl-row {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  font-size: 13px;
}

.mobile-dl-row dt {
  color: var(--zfrp-text-muted);
  flex-shrink: 0;
}

.mobile-dl-row dd {
  margin: 0;
  text-align: right;
  overflow-wrap: anywhere;
}

.mobile-sync-err {
  margin-top: 2px;
}
</style>
