<script setup lang="ts">
import { Edit3, Eye, Plus, RefreshCw, Search, Trash2 } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NIcon,
  NInput,
  NSelect,
  NSpace,
  NTabPane,
  NTabs,
  NTag,
  useMessage,
  type DataTableColumns,
  type SelectOption,
} from 'naive-ui'
import { computed, h, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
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
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import {
  createCoalescedScheduler,
  createStaleResource,
  createVersionedChannel,
} from '@/utils/requestGuard'
import {
  formatTrafficCompact,
  getTunnelTypeMeta,
  type Tunnel,
  type TunnelType,
  TUNNEL_TYPES,
} from './tunnels/tunnelMeta'

const TunnelDetailDrawer = defineRetryableAsyncComponent(
  () => import('./tunnels/TunnelDetailDrawer.vue'),
  { overlay: true, label: '隧道详情' },
)
const TunnelFormModal = defineRetryableAsyncComponent(
  () => import('./tunnels/TunnelFormModal.vue'),
  { overlay: true, label: '隧道配置表单' },
)
const VisitorFormModal = defineRetryableAsyncComponent(
  () => import('./tunnels/VisitorFormModal.vue'),
  { overlay: true, label: '访问端配置表单' },
)

type Frpc = Schemas['Frpc']
type Frps = Schemas['Frps']
type NodeItem = Schemas['Node']
type TunnelStatus = Schemas['TunnelStatus']
type Visitor = Schemas['Visitor']

const route = useRoute()
const router = useRouter()
const message = useMessage()
const confirm = useConfirm()

const TUNNEL_TAB_NAMES = ['tunnels', 'visitors'] as const
const activeTab = ref<string>('tunnels')
const { getTabProps, getTabId, getPanelId } = useTabKeyboard(TUNNEL_TAB_NAMES, activeTab, {
  idPrefix: 'tunnels-tab',
  label: '隧道与访问端页面视图',
})

const loading = ref(false)
const loadError = ref<unknown>(null)
const tunnels = ref<Tunnel[]>([])
const pagination = reactive({
  page: 1,
  pageSize: 20,
  total: 0,
})

const filters = reactive({
  q: '',
  frps_id: '',
  frpc_id: '',
  type: '' as '' | TunnelType,
  status: '' as '' | TunnelStatus,
  enabled: '' as '' | 'true' | 'false',
})

const frpsList = ref<Frps[]>([])
const frpcList = ref<Frpc[]>([])
const nodes = ref<NodeItem[]>([])

const nodeOnlineMap = computed(() => new Map(nodes.value.map((node) => [node.id, node.online])))

const visitorsLoading = ref(false)
const visitorsError = ref<unknown>(null)
const visitors = ref<Visitor[]>([])


const checkedIds = ref<Array<string | number>>([])
const batchLoading = ref(false)
const batchResult = ref<Schemas['BatchResult'] | null>(null)

// 弹窗与抽屉
const tunnelFormOpen = ref(false)
const editingTunnel = ref<Tunnel | null>(null)
const defaultTunnelFrpcId = ref('')

const detailOpen = ref(false)
const selectedTunnelId = ref<string | null>(null)

const visitorFormOpen = ref(false)
const editingVisitor = ref<Visitor | null>(null)
const defaultVisitorTunnelId = ref('')
const defaultVisitorTunnel = ref<Tunnel | null>(null)

const deleteTarget = ref<Tunnel | null>(null)
const deleting = ref(false)
const deleteError = ref<unknown>(null)

const deleteVisitorTarget = ref<Visitor | null>(null)
const deletingVisitor = ref(false)
const deleteVisitorError = ref<unknown>(null)

// 新建成功后的下一步与访问地址引导
const createdBannerTunnel = ref<Tunnel | null>(null)

// 请求序号与过期状态，防止旧响应覆盖新响应并支持按可见消费按需刷新
const tunnelsRes = createStaleResource()
const refsRes = createStaleResource()
const visitorsRes = createStaleResource()
const selectedTunnelChannel = createVersionedChannel()

// 缓存已打开详情抽屉的隧道对象，避免筛选/翻页引起空白
const cachedSelectedTunnel = ref<Tunnel | null>(null)

const selectedTunnel = computed(
  () => tunnels.value.find((t) => t.id === selectedTunnelId.value) ?? cachedSelectedTunnel.value,
)

const getNodeOnline = useMissingSyncNodeOnline(
  () => nodeOnlineMap.value,
  () => {
    const rows = [...tunnels.value, ...visitors.value]
    const current = detailOpen.value ? selectedTunnel.value : null
    return (current ? [...rows, current] : rows).map((item) => ({ nodeId: item.node_id, sync: item.sync }))
  },
)

const frpsFilterOptions = computed<SelectOption[]>(() => [
  { label: '全部服务端', value: '' },
  ...frpsList.value.map((f) => ({ label: f.name, value: f.id })),
])

const frpcFilterOptions = computed<SelectOption[]>(() => [
  { label: '全部设备连接', value: '' },
  ...frpcList.value.map((c) => ({ label: `${c.name} (${c.frps_name})`, value: c.id })),
])

const typeFilterOptions: SelectOption[] = [
  { label: '全部类型', value: '' },
  ...TUNNEL_TYPES.map((t) => ({ label: t.label, value: t.value })),
]

const statusFilterOptions: SelectOption[] = [
  { label: '全部状态', value: '' },
  { label: '运行中', value: 'running' },
  { label: '等待中', value: 'waiting' },
  { label: '隧道错误', value: 'error' },
  { label: '离线', value: 'offline' },
  { label: '未知', value: 'unknown' },
]

const enabledFilterOptions: SelectOption[] = [
  { label: '全部启停', value: '' },
  { label: '仅已启用', value: 'true' },
  { label: '仅已停用', value: 'false' },
]

async function refreshSelectedTunnel(tunnelId: string) {
  const token = selectedTunnelChannel.begin()
  if (token < 0) return
  try {
    const item = await unwrap(api.GET('/tunnels/{id}', { params: { path: { id: tunnelId } } }))
    if (!selectedTunnelChannel.isCurrent(token) || selectedTunnelId.value !== tunnelId) return
    cachedSelectedTunnel.value = item
  } catch {
    // 单独刷新失败时保留现有缓存，避免详情闪断
  }
}

async function loadTunnels() {
  const attempt = tunnelsRes.begin()
  if (attempt.token < 0) return
  loading.value = true
  loadError.value = null
  try {
    const query: {
      page: number
      page_size: number
      frps_id?: string
      frpc_id?: string
      type?: TunnelType
      status?: TunnelStatus
      enabled?: boolean
      q?: string
    } = {
      page: pagination.page,
      page_size: pagination.pageSize,
    }
    if (filters.frps_id) query.frps_id = filters.frps_id
    if (filters.frpc_id) query.frpc_id = filters.frpc_id
    if (filters.type) query.type = filters.type
    if (filters.status) query.status = filters.status
    if (filters.enabled === 'true') query.enabled = true
    if (filters.enabled === 'false') query.enabled = false
    if (filters.q.trim()) query.q = filters.q.trim()

    const res = await unwrap(api.GET('/tunnels', { params: { query } }))
    if (!attempt.isCurrent()) return
    if (res.items.length === 0 && pagination.page > 1 && res.total > 0) {
      pagination.page -= 1
      if (!tunnelsRes.isDisposed()) {
        await loadTunnels()
      }
      return
    }
    attempt.markSucceeded()
    tunnels.value = res.items
    pagination.total = res.total
    const idSet = new Set(res.items.map((t) => t.id))
    checkedIds.value = checkedIds.value.filter((id) => idSet.has(String(id)))
    if (detailOpen.value && selectedTunnelId.value && !tunnelsRes.isDisposed()) {
      const fresh = res.items.find((t) => t.id === selectedTunnelId.value)
      if (fresh) {
        selectedTunnelChannel.invalidate()
        cachedSelectedTunnel.value = fresh
      } else {
        void refreshSelectedTunnel(selectedTunnelId.value)
      }
    }
  } catch (err) {
    if (!attempt.markFailed()) return
    loadError.value = err
  } finally {
    if (attempt.isCurrent()) loading.value = false
  }
}

async function loadRefs() {
  const attempt = refsRes.begin()
  if (attempt.token < 0) return
  const [frpsOut, frpcOut, nodesOut] = await Promise.allSettled([
    unwrap(api.GET('/frps')),
    unwrap(api.GET('/frpc')),
    unwrap(api.GET('/nodes', { params: { query: { page: 1, page_size: 100 } } })),
  ])
  if (!attempt.isCurrent()) return
  if (frpsOut.status === 'fulfilled') frpsList.value = frpsOut.value.items
  if (frpcOut.status === 'fulfilled') frpcList.value = frpcOut.value.items
  if (nodesOut.status === 'fulfilled') nodes.value = nodesOut.value.items
  if (frpsOut.status === 'fulfilled' && frpcOut.status === 'fulfilled') {
    attempt.markSucceeded()
  } else {
    attempt.markFailed()
  }
}

async function loadVisitors() {
  const attempt = visitorsRes.begin()
  if (attempt.token < 0) return
  visitorsLoading.value = true
  visitorsError.value = null
  try {
    const res = await unwrap(api.GET('/visitors'))
    if (!attempt.markSucceeded()) return
    visitors.value = res.items
  } catch (err) {
    if (!attempt.markFailed()) return
    visitorsError.value = err
  } finally {
    if (attempt.isCurrent()) visitorsLoading.value = false
  }
}

async function loadAll() {
  await Promise.all([loadTunnels(), loadRefs(), loadVisitors()])
}

const tunnelFormLoaded = ref(false)
const detailLoaded = ref(false)
const visitorFormLoaded = ref(false)

const topicScheduler = createCoalescedScheduler((topics) => {
  const isResync = topics.has('*')
  const tunnelsTouched =
    isResync ||
    topics.has('traffic.updated') ||
    topics.has('tunnel.changed') ||
    topics.has('instance.changed') ||
    topics.has('revision.changed') ||
    topics.has('node.changed')
  const visitorsTouched =
    isResync ||
    topics.has('tunnel.changed') ||
    topics.has('instance.changed') ||
    topics.has('revision.changed') ||
    topics.has('node.changed')
  const needRefs = isResync || topics.has('instance.changed') || topics.has('node.changed')

  if (tunnelsTouched) tunnelsRes.markStale()
  if (visitorsTouched) visitorsRes.markStale()
  if (needRefs) refsRes.markStale()

  if (isResync) {
    void loadAll()
    return
  }
  if (tunnelsTouched && (activeTab.value === 'tunnels' || detailOpen.value)) {
    void loadTunnels()
  }
  if (visitorsTouched && (activeTab.value === 'visitors' || detailOpen.value)) {
    void loadVisitors()
  }
  if (needRefs) {
    void loadRefs()
  }
})

function scheduleTopicRefresh(topic: string) {
  topicScheduler.schedule(topic)
}

function applyFilters() {
  pagination.page = 1
  void loadTunnels()
}

function openCreateTunnel(frpcId = '') {
  tunnelFormLoaded.value = true
  editingTunnel.value = null
  defaultTunnelFrpcId.value = frpcId
  tunnelFormOpen.value = true
}

function openEditTunnel(tunnel: Tunnel) {
  tunnelFormLoaded.value = true
  editingTunnel.value = tunnel
  tunnelFormOpen.value = true
}

function openDetail(tunnel: Tunnel) {
  detailLoaded.value = true
  selectedTunnelChannel.invalidate()
  selectedTunnelId.value = tunnel.id
  cachedSelectedTunnel.value = tunnel
  detailOpen.value = true
  if (tunnelsRes.needsRefresh()) {
    void loadTunnels()
  }
  if (visitorsRes.needsRefresh()) {
    void loadVisitors()
  }
}

function openCreateVisitor(tunnel?: Tunnel) {
  visitorFormLoaded.value = true
  editingVisitor.value = null
  defaultVisitorTunnelId.value = tunnel?.id ?? ''
  defaultVisitorTunnel.value = tunnel ?? null
  visitorFormOpen.value = true
}

function openEditVisitor(visitor: Visitor) {
  visitorFormLoaded.value = true
  editingVisitor.value = visitor
  defaultVisitorTunnel.value = null
  visitorFormOpen.value = true
}

async function handleRedeploy(frpcId: string) {
  try {
    await unwrap(
      api.POST('/instances/{id}/redeploy', {
        params: { path: { id: frpcId } },
      }),
    )
    message.success('已触发重新下发')
    await loadAll()
  } catch (err) {
    message.error(err instanceof Error ? err.message : '重新下发失败')
  }
}

async function handleBatch(action: 'enable' | 'disable' | 'delete') {
  const ids = checkedIds.value.map(String)
  if (ids.length === 0) return

  if (action === 'delete') {
    const ok = await confirm({
      title: `确认批量删除选中的 ${ids.length} 条隧道？`,
      content: '删除后将同步移除指向这些隧道的访问端，且无法恢复。',
      confirmText: '确认批量删除',
      danger: true,
    })
    if (!ok) return
  } else if (action === 'disable') {
    const ok = await confirm({
      title: `确认批量停用选中的 ${ids.length} 条隧道？`,
      content: '停用后这些隧道会立即停止转发服务（固定远程端口仍会保留占用），直到再次启用。',
      confirmText: '确认停用',
    })
    if (!ok) return
  }

  batchLoading.value = true
  batchResult.value = null
  try {
    const res = await unwrap(
      api.POST('/tunnels/batch', {
        body: { action, ids },
      }),
    )
    batchResult.value = res
    if (res.failed.length === 0) {
      message.success(`批量操作完成：${res.succeeded.length} 条成功`)
    } else {
      message.warning(`部分完成：${res.succeeded.length} 条成功，${res.failed.length} 条失败`)
    }
    checkedIds.value = []
    await loadAll()
  } catch (err) {
    message.error(err instanceof Error ? err.message : '批量操作失败')
  } finally {
    batchLoading.value = false
  }
}

async function confirmDeleteTunnel() {
  if (!deleteTarget.value) return
  deleting.value = true
  deleteError.value = null
  try {
    await unwrap(
      api.DELETE('/tunnels/{id}', {
        params: { path: { id: deleteTarget.value.id } },
      }),
    )
    message.success(`已删除隧道「${deleteTarget.value.name}」`)
    if (selectedTunnelId.value === deleteTarget.value.id) {
      detailOpen.value = false
      selectedTunnelId.value = null
    }
    deleteTarget.value = null
    await loadAll()
  } catch (err) {
    deleteError.value = err
  } finally {
    deleting.value = false
  }
}

async function confirmDeleteVisitor() {
  if (!deleteVisitorTarget.value) return
  deletingVisitor.value = true
  deleteVisitorError.value = null
  try {
    await unwrap(
      api.DELETE('/visitors/{id}', {
        params: { path: { id: deleteVisitorTarget.value.id } },
      }),
    )
    message.success(`已删除访问端「${deleteVisitorTarget.value.name}」`)
    deleteVisitorTarget.value = null
    await loadVisitors()
  } catch (err) {
    deleteVisitorError.value = err
  } finally {
    deletingVisitor.value = false
  }
}

function handleTunnelReloaded(fresh: Tunnel) {
  editingTunnel.value = fresh
  const idx = tunnels.value.findIndex((t) => t.id === fresh.id)
  if (idx !== -1) {
    tunnels.value[idx] = fresh
  }
  if (selectedTunnelId.value === fresh.id) {
    cachedSelectedTunnel.value = fresh
  }
}

function handleTunnelSaved(saved: Tunnel, created: boolean) {
  message.success(created ? `隧道「${saved.name}」已创建并排队下发` : `隧道「${saved.name}」已更新`)
  if (created) {
    createdBannerTunnel.value = saved
  }
  void loadAll()
}

function handleVisitorSaved(saved: Visitor, created: boolean) {
  message.success(created ? `访问端「${saved.name}」已创建` : `访问端「${saved.name}」已更新`)
  activeTab.value = 'visitors'
  void loadVisitors()
}

const tunnelColumns = computed<DataTableColumns<Tunnel>>(() => [
  {
    type: 'selection',
    width: 44,
  },
  {
    title: '名称 / 所属',
    key: 'name',
    minWidth: 170,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('div', { class: 'cell-badges' }, [
          h('span', { class: 'cell-primary' }, row.name),
          h(NTag, { size: 'small', bordered: false }, () => row.type.toUpperCase()),
          !row.enabled ? h(StatusBadge, { kind: 'enabled', value: false }) : null,
        ]),
        h('span', { class: 'cell-sub' }, `${row.node_name} → ${row.frps_name}`),
      ]),
  },
  {
    title: '本地目标',
    key: 'local',
    minWidth: 140,
    render: (row) =>
      row.options?.plugin
        ? h('span', { class: 'mono cell-sub' }, `插件：${row.options.plugin.type}`)
        : h('span', { class: 'mono' }, `${row.local_ip}:${row.local_port ?? '—'}`),
  },
  {
    title: '访问地址',
    key: 'access_addresses',
    minWidth: 220,
    render: (row) => {
      if (row.access_addresses.length > 0) {
        const first = row.access_addresses[0]!
        return h('div', { class: 'cell-stack' }, [
          h('div', { class: 'cell-inline' }, [
            h('span', { class: 'mono addr-inline' }, first),
            h(CopyButton, {
              text: first,
              iconOnly: true,
              quaternary: true,
              size: 'tiny',
            }),
          ]),
          row.access_addresses.length > 1
            ? h('span', { class: 'cell-sub' }, `等 ${row.access_addresses.length} 个地址`)
            : null,
        ])
      }
      if (getTunnelTypeMeta(row.type).isPrivate) {
        return h('span', { class: 'cell-sub' }, '需通过访问端连接')
      }
      return h('span', { class: 'cell-sub' }, '—')
    },
  },
  {
    title: '运行与下发状态',
    key: 'status',
    minWidth: 210,
    render: (row) => {
      const nodeOnline = getNodeOnline(row.node_id)
      return h('div', { class: 'cell-stack' }, [
        h('div', { class: 'cell-badges' }, [
          h(StatusBadge, { kind: 'tunnel', value: row.status }),
          h(StatusBadge, { kind: 'sync', sync: row.sync, nodeOnline }),
        ]),
        row.status === 'error' && row.status_error
          ? h('span', { class: 'cell-error-text' }, row.status_error)
          : row.sync.status === 'failed' && row.sync.error
            ? h('span', { class: 'cell-error-text' }, row.sync.error)
            : row.sync.status === 'pending' && row.sync.error
              ? h('span', { class: 'cell-wait-text' }, `等待原因：${row.sync.error}`)
              : h(
                  'span',
                  { class: 'cell-sub mono' },
                  `修订 #${row.sync.applied_revision}/${row.sync.latest_revision}`,
                ),
      ])
    },
  },
  {
    title: '今日流量',
    key: 'traffic_today',
    minWidth: 110,
    render: (row) => {
      const txt = formatTrafficCompact(row.traffic_today)
      return h('span', { class: row.traffic_today ? 'mono' : 'cell-sub' }, txt)
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 220,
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
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              openEditTunnel(row)
            },
          },
          { default: () => '编辑' },
        ),
        row.sync.status === 'failed'
          ? h(
              NButton,
              {
                size: 'small',
                type: 'warning',
                secondary: true,
                onClick: (e: MouseEvent) => {
                  e.stopPropagation()
                  void handleRedeploy(row.frpc_id)
                },
              },
              { default: () => '重试' },
            )
          : null,
        h(
          NButton,
          {
            size: 'small',
            type: 'error',
            quaternary: true,
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              deleteError.value = null
              deleteTarget.value = row
            },
          },
          { default: () => '删除' },
        ),
      ]),
  },
])

const visitorColumns = computed<DataTableColumns<Visitor>>(() => [
  {
    title: '名称 / 类型',
    key: 'name',
    minWidth: 170,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('div', { class: 'cell-badges' }, [
          h('span', { class: 'cell-primary' }, row.name),
          h(NTag, { size: 'small', bordered: false }, () => row.type.toUpperCase()),
          h(StatusBadge, { kind: 'enabled', value: row.enabled }),
        ]),
        h('span', { class: 'cell-sub' }, `设备：${row.node_name}`),
      ]),
  },
  {
    title: '目标隧道',
    key: 'tunnel_name',
    minWidth: 150,
    render: (row) => h('span', {}, row.tunnel_name),
  },
  {
    title: '本地监听地址',
    key: 'bind',
    minWidth: 180,
    render: (row) =>
      h('div', { class: 'cell-inline' }, [
        h('span', { class: 'mono' }, `${row.bind_addr}:${row.bind_port}`),
        h(CopyButton, {
          text: `${row.bind_addr}:${row.bind_port}`,
          iconOnly: true,
          quaternary: true,
          size: 'tiny',
        }),
      ]),
  },
  {
    title: '下发状态',
    key: 'sync',
    minWidth: 170,
    render: (row) => {
      const nodeOnline = getNodeOnline(row.node_id)
      return h('div', { class: 'cell-stack' }, [
        h(StatusBadge, { kind: 'sync', sync: row.sync, nodeOnline }),
        row.sync.status === 'failed' && row.sync.error
          ? h('span', { class: 'cell-error-text' }, row.sync.error)
          : row.sync.status === 'pending' && row.sync.error
            ? h('span', { class: 'cell-wait-text' }, `等待原因：${row.sync.error}`)
            : null,
      ])
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 150,
    render: (row) =>
      h(NSpace, { size: 6 }, () => [
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            onClick: () => openEditVisitor(row),
          },
          { default: () => '编辑' },
        ),
        h(
          NButton,
          {
            size: 'small',
            type: 'error',
            quaternary: true,
            onClick: () => {
              deleteVisitorError.value = null
              deleteVisitorTarget.value = row
            },
          },
          { default: () => '删除' },
        ),
      ]),
  },
])

watch(
  () => ({ ...route.query }),
  (q) => {
    if (typeof q.frpc_id === 'string' && q.frpc_id) {
      filters.frpc_id = q.frpc_id
    }
    if (q.tab === 'visitors') {
      activeTab.value = 'visitors'
    }
    if (q.action === 'create') {
      const frpcId = typeof q.frpc_id === 'string' ? q.frpc_id : ''
      openCreateTunnel(frpcId)
      const { action: _a, ...rest } = route.query
      void router.replace({ query: rest })
    }
  },
  { immediate: true },
)

watch(activeTab, (tab) => {
  if (tab === 'tunnels' && tunnelsRes.needsRefresh()) {
    void loadTunnels()
  } else if (tab === 'visitors' && visitorsRes.needsRefresh()) {
    void loadVisitors()
  }
  if (refsRes.needsRefresh()) {
    void loadRefs()
  }
})

useRealtimeSubscription(
  ['tunnel.changed', 'instance.changed', 'revision.changed', 'node.changed', 'traffic.updated'],
  {
    onEvent: (ev) => {
      scheduleTopicRefresh(ev.topic)
    },
    onResync: () => {
      scheduleTopicRefresh('*')
    },
  },
)

onMounted(() => {
  void loadAll()
})

onUnmounted(() => {
  topicScheduler.dispose()
  tunnelsRes.dispose()
  refsRes.dispose()
  visitorsRes.dispose()
  selectedTunnelChannel.dispose()
})
</script>

<template>
  <div class="tunnels-page">
    <PageHeader title="隧道与访问端" subtitle="管理穿透隧道、冲突检查、访问地址及私有隧道访问端">
      <template #actions>
        <NButton secondary @click="loadAll">
          <template #icon>
            <NIcon :component="RefreshCw" aria-hidden="true" />
          </template>
          刷新
        </NButton>
        <NButton secondary @click="openCreateVisitor()">
          <template #icon>
            <NIcon :component="Plus" aria-hidden="true" />
          </template>
          新建访问端
        </NButton>
        <NButton type="primary" @click="openCreateTunnel(filters.frpc_id)">
          <template #icon>
            <NIcon :component="Plus" aria-hidden="true" />
          </template>
          新建隧道
        </NButton>
      </template>
    </PageHeader>

    <NAlert
      v-if="createdBannerTunnel"
      type="success"
      :title="`隧道「${createdBannerTunnel.name}」已创建`"
      closable
      @close="createdBannerTunnel = null"
    >
      <div v-if="createdBannerTunnel.access_addresses.length > 0" class="created-banner">
        <span>请等待下发状态变为“已生效”且隧道为“运行中”后，通过下方地址访问服务：</span>
        <div class="addr-chips">
          <div
            v-for="addr in createdBannerTunnel.access_addresses"
            :key="addr"
            class="addr-chip"
          >
            <span class="mono">{{ addr }}</span>
            <CopyButton :text="addr" label="复制访问地址" type="primary" />
          </div>
        </div>
      </div>
      <div v-else-if="getTunnelTypeMeta(createdBannerTunnel.type).isPrivate" class="created-banner">
        <span>
          {{ createdBannerTunnel.type.toUpperCase() }} 隧道不会暴露公网端口。下一步：在访问端设备上新建「访问端（Visitor）」，即可通过本地端口访问。
        </span>
        <NButton size="small" type="primary" @click="openCreateVisitor(createdBannerTunnel)">
          立即新建访问端
        </NButton>
      </div>
      <span v-else>隧道已保存并排队下发至设备。</span>
    </NAlert>

    <NAlert
      v-if="batchResult && batchResult.failed.length > 0"
      type="warning"
      :title="`批量操作部分失败（成功 ${batchResult.succeeded.length}，失败 ${batchResult.failed.length}）`"
      closable
      @close="batchResult = null"
    >
      <ul class="batch-fail-list">
        <li v-for="item in batchResult.failed" :key="item.id">
          <span class="mono">{{ tunnels.find((t) => t.id === item.id)?.name || item.id }}</span>
          （{{ item.code }}）：{{
            item.code === 'deleting'
              ? `${item.message}（所属 frpc 正在删除，不可批量启停；批量删除仍允许）`
              : item.message
          }}
        </li>
      </ul>
    </NAlert>

    <NTabs v-model:value="activeTab" type="line" animated>
      <NTabPane
        :id="getPanelId('tunnels')"
        name="tunnels"
        :tab="`隧道列表 (${pagination.total})`"
        role="tabpanel"
        :aria-labelledby="getTabId('tunnels')"
        :tab-props="getTabProps('tunnels')"
      >
        <div class="filter-bar">
          <NInput
            v-model:value="filters.q"
            clearable
            placeholder="搜索名称、备注、端口或域名"
            class="filter-search"
            @keydown.enter="applyFilters"
            @clear="applyFilters"
          >
            <template #prefix>
              <NIcon :component="Search" aria-hidden="true" />
            </template>
          </NInput>
          <NSelect
            v-model:value="filters.frps_id"
            :options="frpsFilterOptions"
            class="filter-select"
            @update:value="applyFilters"
          />
          <NSelect
            v-model:value="filters.frpc_id"
            :options="frpcFilterOptions"
            class="filter-select"
            @update:value="applyFilters"
          />
          <NSelect
            v-model:value="filters.type"
            :options="typeFilterOptions"
            class="filter-select-sm"
            @update:value="applyFilters"
          />
          <NSelect
            v-model:value="filters.status"
            :options="statusFilterOptions"
            class="filter-select-sm"
            @update:value="applyFilters"
          />
          <NSelect
            v-model:value="filters.enabled"
            :options="enabledFilterOptions"
            class="filter-select-sm"
            @update:value="applyFilters"
          />
          <NButton secondary @click="applyFilters">筛选</NButton>
        </div>

        <ErrorAlert :error="loadError" retryable @retry="loadTunnels" />

        <ResponsiveTable
          v-model:checked-row-keys="checkedIds"
          :columns="tunnelColumns"
          :data="tunnels"
          :row-key="(r) => r.id"
          :loading="loading"
          :pagination="pagination"
          :scroll-x="1100"
          @row-click="openDetail"
          @update:page="(p) => ((pagination.page = p), loadTunnels())"
          @update:page-size="
            (s) => {
              pagination.pageSize = s
              pagination.page = 1
              loadTunnels()
            }
          "
        >
          <template v-if="checkedIds.length > 0" #toolbar>
            <div class="batch-bar">
              <span>已选中 {{ checkedIds.length }} 条隧道</span>
              <NSpace>
                <NButton size="small" secondary :loading="batchLoading" @click="handleBatch('enable')">
                  批量启用
                </NButton>
                <NButton size="small" secondary :loading="batchLoading" @click="handleBatch('disable')">
                  批量停用
                </NButton>
                <NButton
                  size="small"
                  type="error"
                  secondary
                  :loading="batchLoading"
                  @click="handleBatch('delete')"
                >
                  批量删除
                </NButton>
              </NSpace>
            </div>
          </template>

          <template #empty>
            <EmptyState
              title="暂无隧道"
              description="先确保已在「设备」页面建立 frpc 到 frps 的连接，然后点击「新建隧道」。"
            >
              <template #actions>
                <NButton type="primary" @click="openCreateTunnel(filters.frpc_id)">新建隧道</NButton>
              </template>
            </EmptyState>
          </template>

          <template #card="{ item }">
            <div class="mobile-card-body">
              <div class="mobile-card-head">
                <div class="mobile-title-wrap">
                  <div class="cell-badges">
                    <strong class="mobile-card-title">{{ item.name }}</strong>
                    <NTag size="small" :bordered="false">{{ item.type.toUpperCase() }}</NTag>
                    <StatusBadge v-if="!item.enabled" kind="enabled" :value="false" />
                  </div>
                  <span class="cell-sub">{{ item.node_name }} → {{ item.frps_name }}</span>
                </div>
                <div class="cell-badges">
                  <StatusBadge kind="tunnel" :value="item.status" />
                  <StatusBadge
                    kind="sync"
                    :sync="item.sync"
                    :node-online="getNodeOnline(item.node_id)"
                  />
                </div>
              </div>

              <dl class="mobile-dl">
                <div class="mobile-dl-row">
                  <dt>本地目标</dt>
                  <dd class="mono">
                    {{
                      item.options?.plugin
                        ? `插件：${item.options.plugin.type}`
                        : `${item.local_ip}:${item.local_port ?? '—'}`
                    }}
                  </dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>访问地址</dt>
                  <dd class="mono">
                    <template v-if="item.access_addresses.length > 0">
                      <div class="mobile-addr-wrap">
                        <span>{{ item.access_addresses[0] }}</span>
                        <CopyButton :text="item.access_addresses[0]!" size="small" label="复制" />
                      </div>
                    </template>
                    <template v-else-if="getTunnelTypeMeta(item.type).isPrivate">需配置访问端</template>
                    <template v-else>—</template>
                  </dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>今日流量</dt>
                  <dd :class="{ mono: Boolean(item.traffic_today) }">
                    {{ formatTrafficCompact(item.traffic_today) }}
                  </dd>
                </div>
              </dl>

              <NAlert
                v-if="item.status === 'error' || item.sync.status === 'failed'"
                type="error"
                :title="item.status === 'error' ? '隧道错误' : '下发失败'"
              >
                {{ item.status_error || item.sync.error || '请点击详情查看原因与处理办法。' }}
              </NAlert>
              <NAlert
                v-else-if="item.sync.status === 'pending' && item.sync.error"
                type="info"
                title="等待下发"
              >
                {{ item.sync.error }}
              </NAlert>
            </div>
          </template>

          <template #card-actions="{ item }">
            <NButton size="small" secondary @click="openDetail(item)">
              <template #icon><NIcon :component="Eye" aria-hidden="true" /></template>
              详情
            </NButton>
            <NButton size="small" secondary @click="openEditTunnel(item)">
              <template #icon><NIcon :component="Edit3" aria-hidden="true" /></template>
              编辑
            </NButton>
            <NButton
              v-if="item.sync.status === 'failed'"
              size="small"
              type="warning"
              secondary
              @click="handleRedeploy(item.frpc_id)"
            >
              重试
            </NButton>
            <NButton
              size="small"
              type="error"
              quaternary
              @click="(deleteError = null), (deleteTarget = item)"
            >
              <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
              删除
            </NButton>
          </template>
        </ResponsiveTable>
      </NTabPane>

      <NTabPane
        :id="getPanelId('visitors')"
        name="visitors"
        :tab="`访问端 (${visitors.length})`"
        role="tabpanel"
        :aria-labelledby="getTabId('visitors')"
        :tab-props="getTabProps('visitors')"
      >
        <ErrorAlert :error="visitorsError" retryable @retry="loadVisitors" />

        <ResponsiveTable
          :columns="visitorColumns"
          :data="visitors"
          :row-key="(r) => r.id"
          :loading="visitorsLoading"
          :scroll-x="820"
        >
          <template #empty>
            <EmptyState
              title="暂无访问端"
              description="stcp、sudp 和 xtcp 安全隧道需要在访问侧设备上新建访问端，才能绑定本地访问端口。"
            >
              <template #actions>
                <NButton type="primary" @click="openCreateVisitor()">新建访问端</NButton>
              </template>
            </EmptyState>
          </template>

          <template #card="{ item }">
            <div class="mobile-card-body">
              <div class="mobile-card-head">
                <div>
                  <div class="cell-badges">
                    <strong class="mobile-card-title">{{ item.name }}</strong>
                    <NTag size="small" :bordered="false">{{ item.type.toUpperCase() }}</NTag>
                    <StatusBadge v-if="!item.enabled" kind="enabled" :value="false" />
                  </div>
                  <span class="cell-sub">{{ item.node_name }} → {{ item.tunnel_name }}</span>
                </div>
                <StatusBadge
                  kind="sync"
                  :sync="item.sync"
                  :node-online="getNodeOnline(item.node_id)"
                />
              </div>
              <dl class="mobile-dl">
                <div class="mobile-dl-row">
                  <dt>本地监听</dt>
                  <dd class="mono">
                    <div class="mobile-addr-wrap">
                      <span>{{ item.bind_addr }}:{{ item.bind_port }}</span>
                      <CopyButton :text="`${item.bind_addr}:${item.bind_port}`" size="small" label="复制" />
                    </div>
                  </dd>
                </div>
              </dl>
              <NAlert
                v-if="item.sync.status === 'failed' && item.sync.error"
                type="error"
                title="下发失败"
              >
                {{ item.sync.error }}
              </NAlert>
              <NAlert
                v-else-if="item.sync.status === 'pending' && item.sync.error"
                type="info"
                title="等待下发"
              >
                {{ item.sync.error }}
              </NAlert>
            </div>
          </template>

          <template #card-actions="{ item }">
            <NButton size="small" secondary @click="openEditVisitor(item)">
              <template #icon><NIcon :component="Edit3" aria-hidden="true" /></template>
              编辑
            </NButton>
            <NButton
              size="small"
              type="error"
              quaternary
              @click="(deleteVisitorError = null), (deleteVisitorTarget = item)"
            >
              <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
              删除
            </NButton>
          </template>
        </ResponsiveTable>
      </NTabPane>
    </NTabs>

    <TunnelFormModal
      v-if="tunnelFormLoaded || tunnelFormOpen"
      v-model:show="tunnelFormOpen"
      :editing="editingTunnel"
      :frpc-list="frpcList"
      :default-frpc-id="defaultTunnelFrpcId"
      @saved="handleTunnelSaved"
      @reloaded="handleTunnelReloaded"
    />

    <TunnelDetailDrawer
      v-if="detailLoaded || detailOpen"
      v-model:show="detailOpen"
      :tunnel="selectedTunnel"
      :visitors="visitors"
      :node-online="selectedTunnel ? getNodeOnline(selectedTunnel.node_id) : null"
      :get-node-online="getNodeOnline"
      @edit="openEditTunnel"
      @create-visitor="openCreateVisitor"
      @refresh="loadAll"
    />

    <VisitorFormModal
      v-if="visitorFormLoaded || visitorFormOpen"
      v-model:show="visitorFormOpen"
      :editing="editingVisitor"
      :default-tunnel-id="defaultVisitorTunnelId"
      :default-tunnel="defaultVisitorTunnel"
      @saved="handleVisitorSaved"
    />

    <ConfirmDialog
      :show="deleteTarget !== null"
      :title="`确认删除隧道「${deleteTarget?.name ?? ''}」？`"
      description="删除隧道会同时删除指向它的所有访问端，并下发更新后的配置到设备。"
      confirm-text="确认删除"
      danger
      :loading="deleting"
      :error="deleteError"
      @update:show="(v) => !v && (deleteTarget = null)"
      @confirm="confirmDeleteTunnel"
    />

    <ConfirmDialog
      :show="deleteVisitorTarget !== null"
      :title="`确认删除访问端「${deleteVisitorTarget?.name ?? ''}」？`"
      description="删除后本地监听端口将停止转发。"
      confirm-text="确认删除"
      danger
      :loading="deletingVisitor"
      :error="deleteVisitorError"
      @update:show="(v) => !v && (deleteVisitorTarget = null)"
      @confirm="confirmDeleteVisitor"
    />
  </div>
</template>

<style scoped>
.tunnels-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.created-banner {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.addr-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.addr-chip {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 4px 8px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface);
}

.batch-fail-list {
  margin: 0;
  padding-left: 18px;
  font-size: 13px;
}

.filter-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-bottom: 12px;
}

.filter-search {
  flex: 1 1 200px;
  max-width: 280px;
}

.filter-select {
  width: 170px;
}

.filter-select-sm {
  width: 130px;
}

@media (max-width: 640px) {
  .filter-search,
  .filter-select,
  .filter-select-sm {
    width: 100%;
    max-width: 100%;
    flex: 1 1 100%;
  }
}

.batch-bar {
  width: 100%;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 8px 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  font-size: 13px;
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

:deep(.cell-badges) {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

:deep(.cell-inline) {
  display: flex;
  flex-wrap: nowrap;
  align-items: center;
  gap: 6px;
  min-width: 0;
}

:deep(.addr-inline) {
  max-width: 210px;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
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

.mobile-card-body {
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

.mobile-title-wrap {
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
  align-items: center;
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

.mobile-addr-wrap {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: flex-end;
  gap: 6px;
}
</style>
