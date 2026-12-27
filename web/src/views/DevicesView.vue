<script setup lang="ts">
import {
  ArrowRight,
  Edit3,
  Eye,
  KeyRound,
  Link2,
  Plus,
  RefreshCw,
  Search,
  Trash2,
  Upload,
} from 'lucide-vue-next'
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
import { onBeforeRouteLeave, useRoute, useRouter } from 'vue-router'
import { api, getErrorMessage, unwrap, type Schemas } from '@/api/client'
import { useRealtimeSubscription } from '@/api/realtime'
import { useMissingSyncNodeOnline } from '@/composables/useMissingSyncNodeOnline'
import {
  ConfirmDialog,
  EmptyState,
  ErrorAlert,
  PageHeader,
  ResponsiveTable,
  StatusBadge,
} from '@/components'
import { formatDateTime, formatRelativeTime } from '@/utils/format'
import { useTabKeyboard } from '@/composables/useTabKeyboard'
import { useSessionStore } from '@/stores/session'
import { defineRetryableAsyncComponent } from '@/utils/asyncComponent'
import {
  createCoalescedScheduler,
  createStaleResource,
  createVersionedChannel,
} from '@/utils/requestGuard'
import type ImportConfigDrawerType from './import/ImportConfigDrawer.vue'
import {
  formatDeletingWait,
  formatOrphanRemoveError,
} from './devices/instanceMeta'

const DeviceDetailDrawer = defineRetryableAsyncComponent(
  () => import('./devices/DeviceDetailDrawer.vue'),
  { overlay: true, label: '设备详情' },
)
const EnrollmentModal = defineRetryableAsyncComponent(
  () => import('./devices/EnrollmentModal.vue'),
  { overlay: true, label: '接入注册码弹窗' },
)
const FrpcDetailDrawer = defineRetryableAsyncComponent(
  () => import('./devices/FrpcDetailDrawer.vue'),
  { overlay: true, label: '客户端详情' },
)
const FrpcFormModal = defineRetryableAsyncComponent(
  () => import('./devices/FrpcFormModal.vue'),
  { overlay: true, label: '连接服务端表单' },
)
const ImportConfigDrawer = defineRetryableAsyncComponent(
  () => import('./import/ImportConfigDrawer.vue'),
  { overlay: true, label: '导入现有配置' },
)

type NodeItem = Schemas['Node']
type NodeRole = Schemas['NodeRole']
type Frpc = Schemas['Frpc']
type Frps = Schemas['Frps']
type Enrollment = Schemas['Enrollment']
type OrphanRow = Schemas['OrphanInstance'] & {
  node_id: string
  node_name: string
}

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const message = useMessage()

const importDrawerOpen = ref(false)
const importDrawerLoaded = ref(false)
const importDrawerRef = ref<InstanceType<typeof ImportConfigDrawerType> | null>(null)

onBeforeRouteLeave(() => {
  if (session.status === 'anonymous') return true
  const guardMsg = importDrawerRef.value?.getLeaveGuardMessage()
  if (guardMsg && !window.confirm(guardMsg)) {
    return false
  }
})

const DEVICE_TAB_NAMES = ['nodes', 'frpc', 'enrollments', 'orphans'] as const
const activeTab = ref<string>('nodes')
const { getTabProps, getTabId, getPanelId } = useTabKeyboard(DEVICE_TAB_NAMES, activeTab, {
  idPrefix: 'devices-tab',
  label: '设备与连接页面视图',
})

// 节点列表状态
const nodesLoading = ref(false)
const nodesError = ref<unknown>(null)
const nodes = ref<NodeItem[]>([])
const nodesPagination = reactive({
  page: 1,
  pageSize: 20,
  total: 0,
})
const nodeFilters = reactive({
  q: '',
  role: '' as '' | NodeRole,
  online: '' as '' | 'true' | 'false',
})

// frpc 与 frps 状态
const frpcLoading = ref(false)
const frpcError = ref<unknown>(null)
const frpcLoaded = ref(false)
const frpsLoaded = ref(false)
const frpcList = ref<Frpc[]>([])
const frpsList = ref<Frps[]>([])

// 注册码状态
const enrollmentsLoading = ref(false)
const enrollmentsError = ref<unknown>(null)
const enrollments = ref<Enrollment[]>([])

// 未记录的实例状态
const orphansLoading = ref(false)
const orphansError = ref<unknown>(null)
const orphans = ref<OrphanRow[]>([])
const failedOrphanNodes = ref<Array<{ id: string; name: string; message: string }>>([])
const orphanCheckedCount = ref(0)
const visibleOrphans = computed(() =>
  nodesScopeFailed.value || nodesStale.value ? [] : orphans.value,
)
const deleteOrphanTarget = ref<OrphanRow | null>(null)
const deletingOrphan = ref(false)
const deleteOrphanError = ref<unknown>(null)
let deleteNodeOrphanSeq = 0
const deleteNodeOrphanStatus = ref<'checking' | 'loaded' | 'error'>('checking')
const deleteNodeOrphanCount = ref<number | null>(null)

// 弹窗与抽屉状态
const enrollOpen = ref(false)
const enrollLoaded = ref(false)
const enrollTargetNode = ref<NodeItem | null>(null)
const enrollDefaultRole = ref<NodeRole>('frpc')

const frpcFormOpen = ref(false)
const frpcFormLoaded = ref(false)
const editingFrpc = ref<Frpc | null>(null)
const defaultFrpcNodeId = ref('')
const defaultFrpcFrpsId = ref('')

const nodeDetailOpen = ref(false)
const nodeDetailLoaded = ref(false)
const selectedNodeId = ref<string | null>(null)

const frpcDetailOpen = ref(false)
const frpcDetailLoaded = ref(false)
const selectedFrpcId = ref<string | null>(null)

const nodesStale = ref(true)
const nodesScopeFailed = ref(false)
const orphansStale = ref(true)
const nodesRes = createStaleResource((s) => {
  nodesStale.value = s
})
const frpcRes = createStaleResource()
const enrollmentsRes = createStaleResource()
const orphansRes = createStaleResource((s) => {
  orphansStale.value = s
})
const selectedNodeChannel = createVersionedChannel()
const selectedFrpcChannel = createVersionedChannel()

// 删除确认
const deleteNodeTarget = ref<NodeItem | null>(null)
const deletingNode = ref(false)
const deleteNodeError = ref<unknown>(null)

const deleteFrpcTarget = ref<Frpc | null>(null)
const deletingFrpc = ref(false)
const deleteFrpcError = ref<unknown>(null)

const deleteEnrollTarget = ref<Enrollment | null>(null)
const deletingEnroll = ref(false)
const deleteEnrollError = ref<unknown>(null)

// 下一步引导提示
const createdFrpcBanner = ref<Frpc | null>(null)

const eventRefreshTick = ref(0)
const nowTick = ref(Date.now())
let waitTicker: ReturnType<typeof setInterval> | null = null

// 缓存当前打开抽屉的对象，避免筛选/翻页导致抽屉空白
const cachedSelectedNode = ref<NodeItem | null>(null)
const cachedSelectedFrpc = ref<Frpc | null>(null)

const nodeMap = computed(() => {
  const m = new Map<string, NodeItem>()
  for (const n of nodes.value) m.set(n.id, n)
  return m
})
const nodeOnlineMap = computed(() => new Map(nodes.value.map((node) => [node.id, node.online])))

const selectedNode = computed(
  () => nodes.value.find((n) => n.id === selectedNodeId.value) ?? cachedSelectedNode.value,
)
const selectedFrpc = computed(
  () => frpcList.value.find((c) => c.id === selectedFrpcId.value) ?? cachedSelectedFrpc.value,
)

const getSyncNodeOnline = useMissingSyncNodeOnline(
  () => nodeOnlineMap.value,
  () => {
    const rows = frpcList.value
    const current = frpcDetailOpen.value ? selectedFrpc.value : null
    return (current ? [...rows, current] : rows).map((item) => ({ nodeId: item.node_id, sync: item.instance.sync }))
  },
)

const roleFilterOptions: SelectOption[] = [
  { label: '全部用途', value: '' },
  { label: 'frpc（内网设备）', value: 'frpc' },
  { label: 'frps（服务端）', value: 'frps' },
  { label: 'hybrid（混合）', value: 'hybrid' },
]

const onlineFilterOptions: SelectOption[] = [
  { label: '全部状态', value: '' },
  { label: '仅在线', value: 'true' },
  { label: '仅离线', value: 'false' },
]

function getFrpcNodeInfo(frpc: Frpc) {
  const n = nodeMap.value.get(frpc.node_id)
  return {
    name: n?.name ?? frpc.instance.node_name,
    online: n ? n.online : null,
  }
}

function nodeFrpcCount(nodeId: string): number {
  return frpcList.value.filter((c) => c.node_id === nodeId).length
}

async function refreshSelectedNode(nodeId: string) {
  const token = selectedNodeChannel.begin()
  if (token < 0) return
  try {
    const item = await unwrap(api.GET('/nodes/{id}', { params: { path: { id: nodeId } } }))
    if (!selectedNodeChannel.isCurrent(token) || selectedNodeId.value !== nodeId) return
    cachedSelectedNode.value = item
  } catch {
    // 单独刷新失败时保留现有缓存，避免详情闪断
  }
}

async function refreshSelectedFrpc(frpcId: string) {
  const token = selectedFrpcChannel.begin()
  if (token < 0) return
  try {
    const item = await unwrap(api.GET('/frpc/{id}', { params: { path: { id: frpcId } } }))
    if (!selectedFrpcChannel.isCurrent(token) || selectedFrpcId.value !== frpcId) return
    cachedSelectedFrpc.value = item
  } catch {
    // 单独刷新失败时保留现有缓存，避免详情闪断
  }
}

async function loadNodes(): Promise<boolean> {
  // 重新加载设备范围前先标脏并作废任何在途的旧范围 orphans 扫描，防止旧结果回写
  nodesRes.markStale()
  const attempt = nodesRes.begin()
  if (attempt.token < 0) return false
  orphansRes.invalidate()
  orphansLoading.value = false
  nodesLoading.value = true
  nodesError.value = null
  nodesScopeFailed.value = false
  try {
    const query: {
      page: number
      page_size: number
      role?: NodeRole
      online?: boolean
      q?: string
    } = {
      page: nodesPagination.page,
      page_size: nodesPagination.pageSize,
    }
    if (nodeFilters.role) query.role = nodeFilters.role
    if (nodeFilters.online === 'true') query.online = true
    if (nodeFilters.online === 'false') query.online = false
    if (nodeFilters.q.trim()) query.q = nodeFilters.q.trim()

    const res = await unwrap(api.GET('/nodes', { params: { query } }))
    if (!attempt.isCurrent()) return false
    if (res.items.length === 0 && nodesPagination.page > 1 && res.total > 0) {
      nodesPagination.page -= 1
      if (!nodesRes.isDisposed()) {
        return await loadNodes()
      }
      return false
    }
    attempt.markSucceeded()
    nodesScopeFailed.value = false
    nodes.value = res.items
    nodesPagination.total = res.total
    if (activeTab.value !== 'orphans') {
      orphansRes.markStale()
    }
    if (nodeDetailOpen.value && selectedNodeId.value && !nodesRes.isDisposed()) {
      const fresh = res.items.find((n) => n.id === selectedNodeId.value)
      if (fresh) {
        selectedNodeChannel.invalidate()
        cachedSelectedNode.value = fresh
      } else {
        void refreshSelectedNode(selectedNodeId.value)
      }
    }
    return true
  } catch (err) {
    if (!attempt.markFailed()) return false
    nodesError.value = err
    nodesScopeFailed.value = true
    orphansRes.invalidate()
    orphansLoading.value = false
    orphans.value = []
    orphansError.value = null
    failedOrphanNodes.value = []
    orphanCheckedCount.value = 0
    orphansRes.markStale()
    return false
  } finally {
    if (attempt.isCurrent()) nodesLoading.value = false
  }
}

async function loadFrpcAndFrps() {
  const attempt = frpcRes.begin()
  if (attempt.token < 0) return
  frpcLoading.value = true
  frpcError.value = null
  try {
    const [frpcResData, frpsOutcome] = await Promise.all([
      unwrap(api.GET('/frpc')),
      Promise.allSettled([unwrap(api.GET('/frps'))]).then(([res]) => res),
    ])
    if (!attempt.isCurrent()) return
    frpcList.value = frpcResData.items
    frpcLoaded.value = true
    if (frpsOutcome.status === 'fulfilled') {
      frpsList.value = frpsOutcome.value.items
      frpsLoaded.value = true
      attempt.markSucceeded()
    } else {
      frpsLoaded.value = false
      attempt.markFailed()
    }
    if (frpcDetailOpen.value && selectedFrpcId.value && !frpcRes.isDisposed()) {
      const fresh = frpcResData.items.find((c) => c.id === selectedFrpcId.value)
      if (fresh) {
        selectedFrpcChannel.invalidate()
        cachedSelectedFrpc.value = fresh
      } else {
        void refreshSelectedFrpc(selectedFrpcId.value)
      }
    }
  } catch (err) {
    if (!attempt.markFailed()) return
    frpcLoaded.value = false
    frpcError.value = err
  } finally {
    if (attempt.isCurrent()) frpcLoading.value = false
  }
}

async function loadEnrollments() {
  const attempt = enrollmentsRes.begin()
  if (attempt.token < 0) return
  enrollmentsLoading.value = true
  enrollmentsError.value = null
  try {
    const res = await unwrap(api.GET('/enrollments'))
    if (!attempt.markSucceeded()) return
    enrollments.value = res.items
  } catch (err) {
    if (!attempt.markFailed()) return
    enrollmentsError.value = err
  } finally {
    if (attempt.isCurrent()) enrollmentsLoading.value = false
  }
}

async function loadOrphans(targetNodes: NodeItem[] = nodes.value) {
  const attempt = orphansRes.begin()
  if (attempt.token < 0) return
  orphanCheckedCount.value = targetNodes.length
  if (targetNodes.length === 0) {
    attempt.markSucceeded()
    orphans.value = []
    orphansError.value = null
    failedOrphanNodes.value = []
    orphansLoading.value = false
    return
  }
  orphansLoading.value = true
  orphansError.value = null
  const settled = await Promise.allSettled(
    targetNodes.map(async (node) => {
      const res = await unwrap(
        api.GET('/nodes/{id}/orphans', {
          params: { path: { id: node.id } },
        }),
      )
      return res.items.map((item) => ({
        ...item,
        node_id: node.id,
        node_name: node.name,
      }))
    }),
  )
  if (!attempt.isCurrent()) return

  const collected: OrphanRow[] = []
  const failed: Array<{ id: string; name: string; message: string }> = []
  let firstError: unknown = null
  let okCount = 0
  settled.forEach((res, idx) => {
    const node = targetNodes[idx]!
    if (res.status === 'fulfilled') {
      okCount += 1
      collected.push(...res.value)
    } else {
      if (!firstError) firstError = res.reason
      failed.push({
        id: node.id,
        name: node.name,
        message: getErrorMessage(res.reason),
      })
    }
  })
  orphans.value = collected
  failedOrphanNodes.value = failed
  if (okCount === 0 && firstError) {
    orphansError.value = firstError
    attempt.markFailed()
  } else if (failed.length > 0) {
    attempt.markFailed()
  } else {
    attempt.markSucceeded()
  }
  orphansLoading.value = false
}

async function refreshOrphansWithFreshNodes() {
  if (orphansRes.isDisposed()) return
  let nodesOk = !nodesScopeFailed.value && !nodesRes.needsRefresh()
  if (!nodesOk) {
    nodesOk = await loadNodes()
    if (orphansRes.isDisposed()) return
  }
  if (!nodesOk) {
    orphansRes.markStale()
    return
  }
  await loadOrphans(nodes.value)
}

async function reloadNodesAndOrphans(resetPage = false) {
  if (resetPage) nodesPagination.page = 1
  const nodesOk = await loadNodes()
  if (orphansRes.isDisposed()) return
  if (nodesOk) {
    await loadOrphans(nodes.value)
  } else {
    orphansRes.markStale()
  }
}

async function loadAll() {
  const [nodesOk] = await Promise.all([loadNodes(), loadFrpcAndFrps(), loadEnrollments()])
  if (orphansRes.isDisposed()) return
  if (nodesOk) {
    await loadOrphans(nodes.value)
  } else {
    orphansRes.markStale()
  }
}

const topicScheduler = createCoalescedScheduler((topics) => {
  const isResync = topics.has('*')
  const nodeTouched = isResync || topics.has('node.changed')
  const frpcTouched =
    isResync ||
    topics.has('node.changed') ||
    topics.has('instance.changed') ||
    topics.has('revision.changed')
  const enrollTouched = isResync || topics.has('node.changed')
  const orphanTouched = isResync || topics.has('node.changed') || topics.has('instance.changed')

  if (nodeTouched) nodesRes.markStale()
  if (frpcTouched) frpcRes.markStale()
  if (enrollTouched) enrollmentsRes.markStale()
  if (orphanTouched) orphansRes.markStale()

  if (isResync) {
    void loadAll()
    return
  }

  // 按实际正在消费的可见视图刷新；设备表同时展示 frpc 连接数，因此 nodes 页同样刷新 frpcList
  const needNodesNow =
    nodeTouched &&
    (activeTab.value === 'nodes' ||
      activeTab.value === 'frpc' ||
      activeTab.value === 'orphans' ||
      nodeDetailOpen.value)
  const needFrpcNow =
    frpcTouched &&
    (activeTab.value === 'nodes' ||
      activeTab.value === 'frpc' ||
      nodeDetailOpen.value ||
      frpcDetailOpen.value)
  const needEnrollmentsNow = enrollTouched && activeTab.value === 'enrollments'
  const needOrphansNow = orphanTouched && activeTab.value === 'orphans'

  let nodesPromise: Promise<boolean> | null = null
  if (needNodesNow) {
    nodesPromise = loadNodes()
  }
  if (needFrpcNow) {
    void loadFrpcAndFrps()
  }
  if (needEnrollmentsNow) {
    void loadEnrollments()
  }
  if (needOrphansNow) {
    if (nodesPromise) {
      void nodesPromise.then((ok) => {
        if (orphansRes.isDisposed() || activeTab.value !== 'orphans') return
        if (ok) {
          void loadOrphans(nodes.value)
        } else {
          orphansRes.markStale()
        }
      })
    } else {
      void refreshOrphansWithFreshNodes()
    }
  }
  if (topics.has('node.event') && nodeDetailOpen.value) {
    eventRefreshTick.value += 1
  }
})

function scheduleTopicRefresh(topic: string) {
  topicScheduler.schedule(topic)
}

function openEnrollModal(targetNode: NodeItem | null = null, role: NodeRole = 'frpc') {
  enrollLoaded.value = true
  enrollTargetNode.value = targetNode
  enrollDefaultRole.value = role
  enrollOpen.value = true
}

function openConnectFrps(node?: NodeItem, frpsId?: string) {
  frpcFormLoaded.value = true
  editingFrpc.value = null
  defaultFrpcNodeId.value = node?.id ?? ''
  defaultFrpcFrpsId.value = frpsId ?? ''
  frpcFormOpen.value = true
}

function openEditFrpc(frpc: Frpc) {
  frpcFormLoaded.value = true
  editingFrpc.value = frpc
  frpcFormOpen.value = true
}

function openNodeDetail(node: NodeItem) {
  nodeDetailLoaded.value = true
  selectedNodeChannel.invalidate()
  selectedNodeId.value = node.id
  cachedSelectedNode.value = node
  nodeDetailOpen.value = true
  if (nodesRes.needsRefresh()) void loadNodes()
  if (frpcRes.needsRefresh()) void loadFrpcAndFrps()
}

function openFrpcDetail(frpc: Frpc) {
  frpcDetailLoaded.value = true
  selectedFrpcChannel.invalidate()
  selectedFrpcId.value = frpc.id
  cachedSelectedFrpc.value = frpc
  frpcDetailOpen.value = true
  if (frpcRes.needsRefresh()) void loadFrpcAndFrps()
  if (nodesRes.needsRefresh()) void loadNodes()
}

function openImportDrawer() {
  importDrawerLoaded.value = true
  importDrawerOpen.value = true
}

async function handleRedeployFrpc(frpc: Frpc) {
  try {
    await unwrap(
      api.POST('/instances/{id}/redeploy', {
        params: { path: { id: frpc.instance.id } },
      }),
    )
    message.success(`已重新下发「${frpc.name}」配置`)
    await loadFrpcAndFrps()
  } catch (err) {
    message.error(err instanceof Error ? err.message : '重新下发失败')
  }
}

function closeDeleteNode() {
  deleteNodeOrphanSeq += 1
  deleteNodeTarget.value = null
}

function openDeleteNode(node: NodeItem) {
  deleteNodeError.value = null
  deleteNodeTarget.value = node
  deleteNodeOrphanCount.value = null
  deleteNodeOrphanStatus.value = 'checking'
  const seq = ++deleteNodeOrphanSeq
  void unwrap(
    api.GET('/nodes/{id}/orphans', {
      params: { path: { id: node.id } },
    }),
  )
    .then((res) => {
      if (seq !== deleteNodeOrphanSeq || deleteNodeTarget.value?.id !== node.id) return
      deleteNodeOrphanCount.value = res.items.length
      deleteNodeOrphanStatus.value = 'loaded'
    })
    .catch(() => {
      if (seq !== deleteNodeOrphanSeq || deleteNodeTarget.value?.id !== node.id) return
      deleteNodeOrphanCount.value = null
      deleteNodeOrphanStatus.value = 'error'
    })
}

async function confirmDeleteNode() {
  if (!deleteNodeTarget.value) return
  deletingNode.value = true
  deleteNodeError.value = null
  try {
    await unwrap(
      api.DELETE('/nodes/{id}', {
        params: { path: { id: deleteNodeTarget.value.id } },
      }),
    )
    message.success(`已删除节点「${deleteNodeTarget.value.name}」`)
    if (selectedNodeId.value === deleteNodeTarget.value.id) {
      nodeDetailOpen.value = false
      selectedNodeId.value = null
    }
    deleteNodeTarget.value = null
    await loadAll()
  } catch (err) {
    deleteNodeError.value = err
  } finally {
    deletingNode.value = false
  }
}

async function confirmDeleteFrpc() {
  if (!deleteFrpcTarget.value) return
  deletingFrpc.value = true
  deleteFrpcError.value = null
  try {
    await unwrap(
      api.DELETE('/frpc/{id}', {
        params: { path: { id: deleteFrpcTarget.value.id } },
      }),
    )
    message.success(`已受理移除连接「${deleteFrpcTarget.value.name}」`)
    if (selectedFrpcId.value === deleteFrpcTarget.value.id) {
      frpcDetailOpen.value = false
      selectedFrpcId.value = null
    }
    deleteFrpcTarget.value = null
    await loadAll()
  } catch (err) {
    deleteFrpcError.value = err
  } finally {
    deletingFrpc.value = false
  }
}

async function confirmDeleteEnrollment() {
  if (!deleteEnrollTarget.value) return
  deletingEnroll.value = true
  deleteEnrollError.value = null
  try {
    await unwrap(
      api.DELETE('/enrollments/{id}', {
        params: { path: { id: deleteEnrollTarget.value.id } },
      }),
    )
    message.success('已作废该注册码')
    deleteEnrollTarget.value = null
    await loadEnrollments()
  } catch (err) {
    deleteEnrollError.value = err
  } finally {
    deletingEnroll.value = false
  }
}

async function confirmDeleteOrphan() {
  if (!deleteOrphanTarget.value) return
  deletingOrphan.value = true
  deleteOrphanError.value = null
  try {
    await unwrap(
      api.DELETE('/nodes/{id}/orphans/{instance_id}', {
        params: {
          path: {
            id: deleteOrphanTarget.value.node_id,
            instance_id: deleteOrphanTarget.value.instance_id,
          },
        },
      }),
    )
    message.success(`已受理移除未记录实例「${deleteOrphanTarget.value.instance_id}」`)
    deleteOrphanTarget.value = null
    await refreshOrphansWithFreshNodes()
  } catch (err) {
    deleteOrphanError.value = formatOrphanRemoveError(err)
  } finally {
    deletingOrphan.value = false
  }
}

function handleFrpcSaved(saved: Frpc, created: boolean, restarted = true) {
  if (created) {
    message.success(`已建立连接「${saved.name}」并排队下发`)
    createdFrpcBanner.value = saved
  } else if (restarted) {
    message.success(`已更新「${saved.name}」，正在重启生效`)
  } else {
    message.success(`已更新连接名称为「${saved.name}」`)
  }
  void loadAll()
}

function goCreateTunnel(frpc: Frpc) {
  void router.push({ name: 'tunnels', query: { action: 'create', frpc_id: frpc.id } })
}

async function applyNodeFilters() {
  await reloadNodesAndOrphans(true)
}

const nodeColumns = computed<DataTableColumns<NodeItem>>(() => [
  {
    title: '设备名称',
    key: 'name',
    minWidth: 180,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('span', { class: 'cell-primary' }, row.name),
        h('span', { class: 'cell-sub mono' }, row.hostname || row.id),
      ]),
  },
  {
    title: '用途',
    key: 'role',
    width: 96,
    render: (row) => h(NTag, { size: 'small', bordered: false }, () => row.role),
  },
  {
    title: '状态 / 凭证',
    key: 'online',
    minWidth: 160,
    render: (row) =>
      h('div', { class: 'cell-badges' }, [
        h(StatusBadge, { kind: 'online', value: row.online }),
        h(StatusBadge, { kind: 'credential', value: row.credential_status }),
      ]),
  },
  {
    title: '系统与版本',
    key: 'platform',
    minWidth: 160,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('span', { class: 'mono' }, `${row.os || '—'}/${row.arch || '—'}`),
        h('span', { class: 'cell-sub mono' }, `Agent ${row.agent_version || '—'}`),
      ]),
  },
  {
    title: 'frpc 连接',
    key: 'frpc_count',
    width: 100,
    render: (row) =>
      row.role === 'frps'
        ? h('span', { class: 'cell-sub' }, '仅服务端')
        : h('span', { class: 'mono' }, `${nodeFrpcCount(row.id)} 个`),
  },
  {
    title: '最近通信',
    key: 'last_seen_at',
    minWidth: 130,
    render: (row) =>
      h(
        'span',
        { class: 'cell-sub', title: formatDateTime(row.last_seen_at) },
        formatRelativeTime(row.last_seen_at),
      ),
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
              openNodeDetail(row)
            },
          },
          { default: () => '详情' },
        ),
        row.role === 'frpc' || row.role === 'hybrid'
          ? h(
              NButton,
              {
                size: 'small',
                type: 'primary',
                secondary: true,
                onClick: (e: MouseEvent) => {
                  e.stopPropagation()
                  openConnectFrps(row)
                },
              },
              { default: () => '连接 frps' },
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
              openDeleteNode(row)
            },
          },
          { default: () => '删除' },
        ),
      ]),
  },
])

const frpcColumns = computed<DataTableColumns<Frpc>>(() => [
  {
    title: '连接名称 / 设备',
    key: 'name',
    minWidth: 180,
    render: (row) => {
      const node = getFrpcNodeInfo(row)
      return h('div', { class: 'cell-stack' }, [
        h('span', { class: 'cell-primary' }, row.name),
        h('div', { class: 'cell-badges' }, [
          h('span', { class: 'cell-sub' }, node.name),
          node.online !== null
            ? h(StatusBadge, { kind: 'online', value: node.online, size: 'small' })
            : null,
        ]),
      ])
    },
  },
  {
    title: '目标 frps / 协议',
    key: 'frps_name',
    minWidth: 170,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('span', {}, row.frps_name),
        h('span', { class: 'cell-sub mono' }, `协议：${row.transport_protocol}`),
      ]),
  },
  {
    title: '隧道数',
    key: 'tunnel_count',
    width: 90,
    render: (row) => h('span', { class: 'mono' }, `${row.tunnel_count} 条`),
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
    width: 280,
    render: (row) =>
      h(NSpace, { size: 6, wrap: true }, () => [
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              openFrpcDetail(row)
            },
          },
          { default: () => '详情' },
        ),
        h(
          NButton,
          {
            size: 'small',
            type: 'primary',
            secondary: true,
            disabled: Boolean(row.instance.deleting),
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              goCreateTunnel(row)
            },
          },
          { default: () => '建隧道' },
        ),
        h(
          NButton,
          {
            size: 'small',
            secondary: true,
            disabled: Boolean(row.instance.deleting),
            onClick: (e: MouseEvent) => {
              e.stopPropagation()
              openEditFrpc(row)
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
                  void handleRedeployFrpc(row)
                },
              },
              { default: () => '重试' },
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
              deleteFrpcError.value = null
              deleteFrpcTarget.value = row
            },
          },
          { default: () => (row.instance.deleting ? '重试删除' : '删除') },
        ),
      ]),
  },
])

const enrollmentColumns = computed<DataTableColumns<Enrollment>>(() => [
  {
    title: '目标节点',
    key: 'node_name',
    minWidth: 160,
    render: (row) =>
      h('div', { class: 'cell-stack' }, [
        h('span', { class: 'cell-primary' }, row.node_name),
        row.node_id ? h('span', { class: 'cell-sub' }, '重新接入') : null,
      ]),
  },
  {
    title: '用途',
    key: 'role',
    width: 96,
    render: (row) => h(NTag, { size: 'small', bordered: false }, () => row.role),
  },
  {
    title: '状态',
    key: 'status',
    width: 110,
    render: (row) => h(StatusBadge, { kind: 'enrollment', value: row.status }),
  },
  {
    title: '过期时间',
    key: 'expires_at',
    minWidth: 160,
    render: (row) => h('span', { class: 'cell-sub' }, formatDateTime(row.expires_at)),
  },
  {
    title: '创建时间',
    key: 'created_at',
    minWidth: 160,
    render: (row) => h('span', { class: 'cell-sub' }, formatDateTime(row.created_at)),
  },
  {
    title: '操作',
    key: 'actions',
    width: 110,
    render: (row) =>
      row.status === 'pending'
        ? h(
            NButton,
            {
              size: 'small',
              type: 'error',
              quaternary: true,
              onClick: (e: MouseEvent) => {
                e.stopPropagation()
                deleteEnrollError.value = null
                deleteEnrollTarget.value = row
              },
            },
            { default: () => '作废' },
          )
        : h('span', { class: 'cell-sub' }, '—'),
  },
])

const orphanColumns = computed<DataTableColumns<OrphanRow>>(() => [
  {
    title: '实例名称 / ID / 节点',
    key: 'instance_id',
    minWidth: 230,
    render: (row) => {
      const name = row.name.trim()
      return h('div', { class: 'cell-stack' }, [
        name
          ? h('span', { class: 'cell-primary' }, name)
          : h('span', { class: 'cell-primary mono' }, row.instance_id),
        name
          ? h('span', { class: 'cell-sub mono' }, `${row.node_name} · ${row.instance_id}`)
          : h('span', { class: 'cell-sub' }, row.node_name),
      ])
    },
  },
  {
    title: '类型',
    key: 'kind',
    width: 90,
    render: (row) => h(NTag, { size: 'small', bordered: false }, () => row.kind),
  },
  {
    title: '状态',
    key: 'state',
    minWidth: 200,
    render: (row) => {
      const detachedAt = row.detached_at
      return h('div', { class: 'cell-stack' }, [
        h('div', { class: 'cell-badges' }, [
          h(StatusBadge, { kind: 'instance', value: row.state }),
          detachedAt
            ? h(NTag, { size: 'small', type: 'info', bordered: false }, () => '已解除管理')
            : null,
          row.removing
            ? h(NTag, { size: 'small', type: 'warning', bordered: false }, () => '移除中')
            : null,
        ]),
        detachedAt
          ? h(
              'span',
              { class: 'cell-sub' },
              '已解除管理（设备尚未重新接入，frp 可能仍在运行）',
            )
          : null,
      ])
    },
  },
  {
    title: 'frp 版本',
    key: 'version',
    width: 110,
    render: (row) => h('span', { class: 'mono' }, row.version || '未知'),
  },
  {
    title: '最近发现',
    key: 'last_seen_at',
    minWidth: 140,
    render: (row) =>
      h(
        'span',
        { class: 'cell-sub', title: formatDateTime(row.last_seen_at) },
        formatRelativeTime(row.last_seen_at),
      ),
  },
  {
    title: '操作',
    key: 'actions',
    width: 140,
    render: (row) =>
      h(
        NButton,
        {
          size: 'small',
          type: 'error',
          secondary: true,
          disabled: row.removing || Boolean(row.detached_at),
          onClick: (e: MouseEvent) => {
            e.stopPropagation()
            deleteOrphanError.value = null
            deleteOrphanTarget.value = row
          },
        },
        {
          default: () =>
            row.detached_at
              ? '等待重新接入'
              : row.removing
                ? '等待移除'
                : '确认移除',
        },
      ),
  },
])

watch(
  () => ({ ...route.query }),
  (q) => {
    if (
      q.tab === 'frpc' ||
      q.tab === 'enrollments' ||
      q.tab === 'nodes' ||
      q.tab === 'orphans'
    ) {
      activeTab.value = q.tab
    }
    if (q.action === 'enroll') {
      const role =
        q.role === 'frps' || q.role === 'frpc' || q.role === 'hybrid' ? q.role : 'frpc'
      openEnrollModal(null, role)
      const { action: _a, role: _r, ...rest } = route.query
      void router.replace({ query: rest })
    } else if (q.action === 'connect') {
      activeTab.value = 'frpc'
      const frpsId = typeof q.frps_id === 'string' ? q.frps_id : ''
      openConnectFrps(undefined, frpsId)
      const { action: _a, frps_id: _f, ...rest } = route.query
      void router.replace({ query: rest })
    }
  },
  { immediate: true },
)

watch(activeTab, (tab) => {
  if (tab === 'nodes') {
    if (nodesRes.needsRefresh()) void loadNodes()
    if (frpcRes.needsRefresh()) void loadFrpcAndFrps()
  } else if (tab === 'frpc') {
    if (nodesRes.needsRefresh()) void loadNodes()
    if (frpcRes.needsRefresh()) void loadFrpcAndFrps()
  } else if (tab === 'enrollments') {
    if (enrollmentsRes.needsRefresh()) void loadEnrollments()
  } else if (tab === 'orphans') {
    if (nodesScopeFailed.value || nodesRes.needsRefresh() || orphansRes.needsRefresh()) {
      void refreshOrphansWithFreshNodes()
    }
  }
})

useRealtimeSubscription(['node.changed', 'instance.changed', 'revision.changed', 'node.event'], {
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
  nodesRes.dispose()
  frpcRes.dispose()
  enrollmentsRes.dispose()
  orphansRes.dispose()
  selectedNodeChannel.dispose()
  selectedFrpcChannel.dispose()
  importDrawerRef.value?.clearSecrets()
  if (waitTicker !== null) {
    clearInterval(waitTicker)
    waitTicker = null
  }
})
</script>

<template>
  <div class="devices-page">
    <PageHeader
      title="设备与连接"
      subtitle="创建注册码接入节点，并将内网设备连接到 frps 服务端"
    >
      <template #actions>
        <NButton secondary @click="loadAll">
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
        <NButton secondary @click="openConnectFrps()">
          <template #icon>
            <NIcon :component="Link2" aria-hidden="true" />
          </template>
          连接 frps
        </NButton>
        <NButton type="primary" @click="openEnrollModal(null, 'frpc')">
          <template #icon>
            <NIcon :component="Plus" aria-hidden="true" />
          </template>
          创建注册码
        </NButton>
      </template>
    </PageHeader>

    <NAlert
      v-if="createdFrpcBanner"
      type="success"
      title="设备连接已创建，下一步：新建隧道"
      closable
      @close="createdFrpcBanner = null"
    >
      <div class="next-banner">
        <span>
          连接「{{ createdFrpcBanner.name }}」已保存并排队下发，现在即可为这台设备创建穿透隧道。
        </span>
        <NButton size="small" type="primary" @click="goCreateTunnel(createdFrpcBanner)">
          去新建隧道
          <template #icon>
            <NIcon :component="ArrowRight" aria-hidden="true" />
          </template>
        </NButton>
      </div>
    </NAlert>

    <NAlert
      v-if="visibleOrphans.length > 0"
      type="warning"
      :title="
        orphansStale
          ? `发现 ${visibleOrphans.length} 个未记录的实例（自上次检查后有变更，结果可能已过期）`
          : `发现 ${visibleOrphans.length} 个未记录的实例`
      "
    >
      <div class="next-banner">
        <span>
          节点上存在但面板数据库没有记录的 frp 实例（常见于恢复旧备份之后）。它们仍在运行且不会被自动删除。
        </span>
        <NSpace size="small">
          <NButton
            v-if="orphansStale"
            size="small"
            secondary
            :loading="orphansLoading"
            @click="refreshOrphansWithFreshNodes"
          >
            重新检查
          </NButton>
          <NButton size="small" type="warning" @click="activeTab = 'orphans'">
            查看并确认移除
          </NButton>
        </NSpace>
      </div>
    </NAlert>

    <NTabs v-model:value="activeTab" type="line" animated>
      <NTabPane
        :id="getPanelId('nodes')"
        name="nodes"
        :tab="`设备列表 (${nodesPagination.total})`"
        role="tabpanel"
        :aria-labelledby="getTabId('nodes')"
        :tab-props="getTabProps('nodes')"
      >
        <div class="filter-bar">
          <NInput
            v-model:value="nodeFilters.q"
            clearable
            placeholder="搜索名称、备注或主机名"
            class="filter-search"
            @keydown.enter="applyNodeFilters"
            @clear="applyNodeFilters"
          >
            <template #prefix>
              <NIcon :component="Search" aria-hidden="true" />
            </template>
          </NInput>
          <NSelect
            v-model:value="nodeFilters.role"
            :options="roleFilterOptions"
            class="filter-select"
            @update:value="applyNodeFilters"
          />
          <NSelect
            v-model:value="nodeFilters.online"
            :options="onlineFilterOptions"
            class="filter-select"
            @update:value="applyNodeFilters"
          />
          <NButton secondary @click="applyNodeFilters">筛选</NButton>
        </div>

        <ErrorAlert :error="nodesError" retryable @retry="reloadNodesAndOrphans()" />

        <ResponsiveTable
          :columns="nodeColumns"
          :data="nodes"
          :row-key="(r) => r.id"
          :loading="nodesLoading"
          :pagination="nodesPagination"
          :scroll-x="1000"
          @row-click="openNodeDetail"
          @update:page="(p) => ((nodesPagination.page = p), void reloadNodesAndOrphans())"
          @update:page-size="
            (s) => {
              nodesPagination.pageSize = s
              void reloadNodesAndOrphans(true)
            }
          "
        >
          <template #empty>
            <EmptyState
              title="暂无接入设备"
              description="先点击「创建注册码」获取安装命令，在公网或内网服务器上安装并启动 agent。"
            >
              <template #actions>
                <NButton type="primary" @click="openEnrollModal(null, 'frpc')">创建注册码</NButton>
              </template>
            </EmptyState>
          </template>

          <template #card="{ item }">
            <div class="mobile-card-body">
              <div class="mobile-card-head">
                <div>
                  <strong class="mobile-card-title">{{ item.name }}</strong>
                  <div class="cell-sub mono">{{ item.hostname || item.id }}</div>
                </div>
                <div class="cell-badges">
                  <StatusBadge kind="online" :value="item.online" />
                  <NTag size="small" :bordered="false">{{ item.role }}</NTag>
                </div>
              </div>
              <dl class="mobile-dl">
                <div class="mobile-dl-row">
                  <dt>凭证</dt>
                  <dd><StatusBadge kind="credential" :value="item.credential_status" /></dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>平台</dt>
                  <dd class="mono">{{ item.os }}/{{ item.arch }} · {{ item.agent_version }}</dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>最近通信</dt>
                  <dd>{{ formatRelativeTime(item.last_seen_at) }}</dd>
                </div>
              </dl>
            </div>
          </template>

          <template #card-actions="{ item }">
            <NButton size="small" secondary @click="openNodeDetail(item)">
              <template #icon>
                <NIcon :component="Eye" aria-hidden="true" />
              </template>
              详情
            </NButton>
            <NButton
              v-if="item.role === 'frpc' || item.role === 'hybrid'"
              size="small"
              type="primary"
              secondary
              @click="openConnectFrps(item)"
            >
              <template #icon>
                <NIcon :component="Link2" aria-hidden="true" />
              </template>
              连接 frps
            </NButton>
            <NButton
              size="small"
              type="error"
              quaternary
              @click="openDeleteNode(item)"
            >
              <template #icon>
                <NIcon :component="Trash2" aria-hidden="true" />
              </template>
              删除
            </NButton>
          </template>
        </ResponsiveTable>
      </NTabPane>

      <NTabPane
        :id="getPanelId('frpc')"
        name="frpc"
        :tab="`frpc 连接 (${frpcList.length})`"
        role="tabpanel"
        :aria-labelledby="getTabId('frpc')"
        :tab-props="getTabProps('frpc')"
      >
        <ErrorAlert :error="frpcError" retryable @retry="loadFrpcAndFrps" />

        <ResponsiveTable
          :columns="frpcColumns"
          :data="frpcList"
          :row-key="(r) => r.id"
          :loading="frpcLoading"
          :scroll-x="960"
          @row-click="openFrpcDetail"
        >
          <template #empty>
            <EmptyState
              title="暂无 frpc 连接"
              description="让一台 frpc 或 hybrid 设备连接到 frps 服务端后，即可为它创建隧道。"
            >
              <template #actions>
                <NButton type="primary" @click="openConnectFrps()">连接 frps</NButton>
              </template>
            </EmptyState>
          </template>

          <template #card="{ item }">
            <div class="mobile-card-body">
              <div class="mobile-card-head">
                <div>
                  <strong class="mobile-card-title">{{ item.name }}</strong>
                  <div class="cell-sub">{{ getFrpcNodeInfo(item).name }} → {{ item.frps_name }}</div>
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
                  <dt>协议</dt>
                  <dd class="mono">{{ item.transport_protocol }}</dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>隧道数</dt>
                  <dd class="mono">{{ item.tunnel_count }} 条</dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>修订</dt>
                  <dd class="mono">
                    #{{ item.instance.sync.applied_revision }}/{{ item.instance.sync.latest_revision }}
                  </dd>
                </div>
              </dl>
              <NAlert
                v-if="item.instance.deleting"
                :type="formatDeletingWait(item.instance.deleting_at, nowTick).timedOut ? 'warning' : 'info'"
                :title="`正在等待移除（${formatDeletingWait(item.instance.deleting_at, nowTick).elapsedText}）`"
              >
                <span v-if="formatDeletingWait(item.instance.deleting_at, nowTick).timedOut">
                  设备尚未确认，frp 可能仍在运行。若设备永久失联，可在设备详情执行「解除管理」。
                </span>
                <span v-else>等待节点确认停止并删除实例。</span>
                <div v-if="item.instance.last_error" class="cell-error-text">
                  最近错误：{{ item.instance.last_error }}
                </div>
              </NAlert>
              <NAlert
                v-if="item.instance.sync.status === 'failed'"
                type="error"
                :title="item.instance.sync.error || '配置下发失败'"
              >
                可点击详情查看处理办法，或重试下发。
              </NAlert>
              <NAlert
                v-else-if="item.instance.sync.status === 'pending' && item.instance.sync.error"
                type="info"
                title="等待下发"
              >
                {{ item.instance.sync.error }}
              </NAlert>
            </div>
          </template>

          <template #card-actions="{ item }">
            <NButton size="small" secondary @click="openFrpcDetail(item)">
              <template #icon>
                <NIcon :component="Eye" aria-hidden="true" />
              </template>
              详情
            </NButton>
            <NButton
              size="small"
              type="primary"
              secondary
              :disabled="Boolean(item.instance.deleting)"
              @click="goCreateTunnel(item)"
            >
              建隧道
            </NButton>
            <NButton
              size="small"
              secondary
              :disabled="Boolean(item.instance.deleting)"
              @click="openEditFrpc(item)"
            >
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
              @click="handleRedeployFrpc(item)"
            >
              重试
            </NButton>
            <NButton
              size="small"
              :type="item.instance.deleting ? 'warning' : 'error'"
              :secondary="Boolean(item.instance.deleting)"
              :quaternary="!item.instance.deleting"
              @click="(deleteFrpcError = null), (deleteFrpcTarget = item)"
            >
              <template #icon>
                <NIcon :component="Trash2" aria-hidden="true" />
              </template>
              {{ item.instance.deleting ? '重试删除' : '删除' }}
            </NButton>
          </template>
        </ResponsiveTable>
      </NTabPane>

      <NTabPane
        :id="getPanelId('enrollments')"
        name="enrollments"
        :tab="`注册码 (${enrollments.length})`"
        role="tabpanel"
        :aria-labelledby="getTabId('enrollments')"
        :tab-props="getTabProps('enrollments')"
      >
        <ErrorAlert :error="enrollmentsError" retryable @retry="loadEnrollments" />

        <ResponsiveTable
          :columns="enrollmentColumns"
          :data="enrollments"
          :row-key="(r) => r.id"
          :loading="enrollmentsLoading"
          :scroll-x="780"
        >
          <template #empty>
            <EmptyState
              title="暂无注册码记录"
              description="注册码原文只在创建时显示一次；需要新增或重连设备时请重新创建。"
            >
              <template #actions>
                <NButton type="primary" @click="openEnrollModal(null, 'frpc')">
                  <template #icon>
                    <NIcon :component="KeyRound" aria-hidden="true" />
                  </template>
                  创建注册码
                </NButton>
              </template>
            </EmptyState>
          </template>

          <template #card="{ item }">
            <div class="mobile-card-body">
              <div class="mobile-card-head">
                <div>
                  <strong class="mobile-card-title">{{ item.node_name }}</strong>
                  <div class="cell-sub">{{ item.node_id ? '重新接入' : '新节点' }} · {{ item.role }}</div>
                </div>
                <StatusBadge kind="enrollment" :value="item.status" />
              </div>
              <dl class="mobile-dl">
                <div class="mobile-dl-row">
                  <dt>过期时间</dt>
                  <dd>{{ formatDateTime(item.expires_at) }}</dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>创建时间</dt>
                  <dd>{{ formatDateTime(item.created_at) }}</dd>
                </div>
              </dl>
            </div>
          </template>

          <template #card-actions="{ item }">
            <NButton
              v-if="item.status === 'pending'"
              size="small"
              type="error"
              quaternary
              @click="(deleteEnrollError = null), (deleteEnrollTarget = item)"
            >
              作废注册码
            </NButton>
          </template>
        </ResponsiveTable>
      </NTabPane>

      <NTabPane
        :id="getPanelId('orphans')"
        name="orphans"
        :tab="visibleOrphans.length > 0 ? `未记录的实例 (${visibleOrphans.length})` : '未记录的实例'"
        role="tabpanel"
        :aria-labelledby="getTabId('orphans')"
        :tab-props="getTabProps('orphans')"
      >
        <NAlert type="info" class="mb-alert">
          节点上存在但面板数据库没有记录的 frp 实例通常出现在恢复旧备份之后。它们会继续运行，需管理员确认后才会停止进程并删除本地文件。
          <span v-if="!nodesScopeFailed && !nodesStale && orphanCheckedCount > 0">
            （当前检查范围：设备列表本页筛选结果共 {{ orphanCheckedCount }} 台设备。）
          </span>
        </NAlert>

        <NAlert
          v-if="!nodesLoading && (nodesScopeFailed || nodesStale)"
          type="error"
          title="设备列表加载失败，无法判断"
          class="mb-alert"
        >
          <div>{{ nodesError ? getErrorMessage(nodesError) : '当前页设备范围未就绪，请重试加载设备列表后再检查未记录的实例。' }}</div>
          <div style="margin-top: 8px">
            <NButton size="small" secondary @click="refreshOrphansWithFreshNodes">
              重试加载设备列表
            </NButton>
          </div>
        </NAlert>

        <ErrorAlert
          v-if="!nodesScopeFailed && !nodesStale"
          :error="orphansError"
          retryable
          @retry="refreshOrphansWithFreshNodes"
        />

        <NAlert
          v-if="!nodesScopeFailed && !nodesStale && !orphansError && failedOrphanNodes.length > 0"
          type="warning"
          :title="`有 ${failedOrphanNodes.length} 台设备未能查询未记录的实例`"
          class="mb-alert"
        >
          <ul class="fail-list">
            <li v-for="item in failedOrphanNodes" :key="item.id">
              {{ item.name }}：{{ item.message }}
            </li>
          </ul>
        </NAlert>

        <ResponsiveTable
          :columns="orphanColumns"
          :data="visibleOrphans"
          :row-key="(r) => `${r.node_id}:${r.instance_id}`"
          :loading="nodesLoading || orphansLoading"
          :scroll-x="820"
        >
          <template #empty>
            <EmptyState
              :title="
                nodesLoading || orphansLoading
                  ? '正在检查未记录的实例'
                  : nodesScopeFailed || nodesStale
                    ? '设备列表加载失败，无法判断'
                    : orphansError
                      ? '未记录的实例检查失败'
                      : failedOrphanNodes.length > 0
                        ? '已查询成功的节点暂无未记录的实例'
                        : '暂无未记录的实例'
              "
              :description="
                nodesLoading || orphansLoading
                  ? '正在获取当前页设备列表并查询节点上未记录的 frp 实例。'
                  : nodesScopeFailed || nodesStale
                    ? '当前未能加载本页设备列表，无法判断是否存在未记录的实例，请先重试加载设备列表。'
                    : orphansError
                      ? '设备查询未能成功返回，请点击上方重试按钮重新检查。'
                      : failedOrphanNodes.length > 0
                        ? `另有 ${failedOrphanNodes.length} 台设备查询失败，请查看上方提示或重试。`
                        : `当前检查范围（本页 ${orphanCheckedCount} 台设备）上上报的 frp 实例均已在面板中记录。`
              "
            />
          </template>

          <template #card="{ item }">
            <div class="mobile-card-body">
              <div class="mobile-card-head">
                <div>
                  <strong class="mobile-card-title">
                    {{ item.name.trim() || item.instance_id }}
                  </strong>
                  <div class="cell-sub mono">
                    {{ item.node_name }} · {{ item.kind }}
                    <template v-if="item.name.trim()"> · {{ item.instance_id }}</template>
                  </div>
                </div>
                <div class="cell-badges">
                  <StatusBadge kind="instance" :value="item.state" />
                  <NTag v-if="item.detached_at" size="small" type="info" :bordered="false">
                    已解除管理
                  </NTag>
                  <NTag v-if="item.removing" size="small" type="warning" :bordered="false">
                    移除中
                  </NTag>
                </div>
              </div>
              <NAlert v-if="item.detached_at" type="info" title="设备已解除管理且尚未重新接入">
                已于 {{ formatRelativeTime(item.detached_at) }} 解除管理（设备上的 frp 可能仍在运行），重新接入后才能移除。
              </NAlert>
              <dl class="mobile-dl">
                <div class="mobile-dl-row">
                  <dt>frp 版本</dt>
                  <dd class="mono">{{ item.version || '未知' }}</dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>首次发现</dt>
                  <dd>{{ formatDateTime(item.first_seen_at) }}</dd>
                </div>
                <div class="mobile-dl-row">
                  <dt>最近发现</dt>
                  <dd>{{ formatRelativeTime(item.last_seen_at) }}</dd>
                </div>
              </dl>
            </div>
          </template>

          <template #card-actions="{ item }">
            <NButton
              size="small"
              type="error"
              secondary
              :disabled="item.removing || Boolean(item.detached_at)"
              @click="(deleteOrphanError = null), (deleteOrphanTarget = item)"
            >
              <template #icon><NIcon :component="Trash2" aria-hidden="true" /></template>
              {{
                item.detached_at
                  ? '等待重新接入'
                  : item.removing
                    ? '等待节点移除'
                    : '确认移除'
              }}
            </NButton>
          </template>
        </ResponsiveTable>
      </NTabPane>
    </NTabs>

    <EnrollmentModal
      v-if="enrollLoaded || enrollOpen"
      v-model:show="enrollOpen"
      :target-node="enrollTargetNode"
      :default-role="enrollDefaultRole"
      @created="loadEnrollments"
      @revoked="loadEnrollments"
    />

    <FrpcFormModal
      v-if="frpcFormLoaded || frpcFormOpen"
      v-model:show="frpcFormOpen"
      :editing="editingFrpc"
      :default-node-id="defaultFrpcNodeId"
      :default-frps-id="defaultFrpcFrpsId"
      @saved="handleFrpcSaved"
    />

    <DeviceDetailDrawer
      v-if="nodeDetailLoaded || nodeDetailOpen"
      v-model:show="nodeDetailOpen"
      :node="selectedNode"
      :frpc-list="frpcList"
      :frps-list="frpsList"
      :instances-known="frpcLoaded && frpsLoaded"
      :event-refresh-tick="eventRefreshTick"
      @refresh="loadAll"
      @re-enroll="(n) => openEnrollModal(n)"
      @connect-frps="(n) => openConnectFrps(n)"
      @inspect-frpc="(c) => openFrpcDetail(c)"
    />

    <FrpcDetailDrawer
      v-if="frpcDetailLoaded || frpcDetailOpen"
      v-model:show="frpcDetailOpen"
      :frpc="selectedFrpc"
      :node-name="selectedFrpc ? getFrpcNodeInfo(selectedFrpc).name : ''"
      :node-online="selectedFrpc ? getSyncNodeOnline(selectedFrpc.node_id) : null"
      @refresh="loadAll"
    />

    <ConfirmDialog
      :show="deleteNodeTarget !== null"
      :title="`确认删除节点「${deleteNodeTarget?.name ?? ''}」？`"
      description="删除节点会同时吊销其凭证。若节点上仍存在面板已记录的 frps 或 frpc 实例，删除会被拒绝。"
      confirm-text="确认删除"
      danger
      :loading="deletingNode"
      :error="deleteNodeError"
      @update:show="(v) => !v && closeDeleteNode()"
      @confirm="confirmDeleteNode"
    >
      <NAlert type="warning" title="删除前请确认">
        <ul class="delete-node-notes">
          <li><strong>不会停止设备上正在运行的 frp 进程</strong>。</li>
          <li><strong>未记录的实例不会阻止删除，且其记录会一并删除</strong>（之后面板将失去记录和移除入口）。</li>
          <li><strong>要彻底阻止该设备连接，须更换相关 frps 的 token</strong>，否则其上的 frpc 仍能继续连接服务端。</li>
          <li v-if="deleteNodeOrphanStatus === 'checking'">
            该节点未记录的实例：<strong>正在查询</strong>…
          </li>
          <li v-else-if="deleteNodeOrphanStatus === 'loaded' && deleteNodeOrphanCount !== null">
            该节点未记录的实例：<strong>{{ deleteNodeOrphanCount }} 个</strong>
            <template v-if="deleteNodeOrphanCount > 0">（删除节点时其记录将一并清除）</template>
          </li>
          <li v-else>
            <strong>无法确认</strong>是否有未记录的实例（查询失败，请勿当作 0）。
          </li>
        </ul>
      </NAlert>
    </ConfirmDialog>

    <ConfirmDialog
      :show="deleteFrpcTarget !== null"
      :title="
        deleteFrpcTarget?.instance.deleting
          ? `重试删除 frpc「${deleteFrpcTarget?.name ?? ''}」？`
          : `确认断开并删除 frpc「${deleteFrpcTarget?.name ?? ''}」？`
      "
      :description="
        deleteFrpcTarget?.instance.deleting
          ? '该实例正在等待节点确认移除。上次移除失败时会重新下发移除命令；若仍有未结束的命令，将继续等待设备确认。若设备永久离线，可在设备详情执行「解除管理」。'
          : '将通知设备停止并移除该 frpc 实例。若其下仍有隧道或访问端，删除会被拒绝。'
      "
      :confirm-text="deleteFrpcTarget?.instance.deleting ? '确认重试删除' : '确认删除'"
      danger
      :loading="deletingFrpc"
      :error="deleteFrpcError"
      @update:show="(v) => !v && (deleteFrpcTarget = null)"
      @confirm="confirmDeleteFrpc"
    />

    <ConfirmDialog
      :show="deleteEnrollTarget !== null"
      :title="`作废注册码「${deleteEnrollTarget?.node_name ?? ''}」？`"
      description="作废后该注册码将立即失效，无法再用于 agent 接入。"
      confirm-text="确认作废"
      danger
      :loading="deletingEnroll"
      :error="deleteEnrollError"
      @update:show="(v) => !v && (deleteEnrollTarget = null)"
      @confirm="confirmDeleteEnrollment"
    />

    <ConfirmDialog
      :show="deleteOrphanTarget !== null"
      :title="`确认移除未记录的实例「${deleteOrphanTarget?.instance_id ?? ''}」？`"
      :description="
        deleteOrphanTarget
          ? `将通知节点「${deleteOrphanTarget.node_name}」停止该 ${deleteOrphanTarget.kind} 进程并删除其本地文件，操作不可恢复。若节点离线，将在重连后执行。`
          : ''
      "
      confirm-text="确认移除"
      danger
      :loading="deletingOrphan"
      :error="deleteOrphanError"
      @update:show="(v) => !v && (deleteOrphanTarget = null)"
      @confirm="confirmDeleteOrphan"
    />

    <ImportConfigDrawer
      v-if="importDrawerLoaded || importDrawerOpen"
      ref="importDrawerRef"
      v-model:show="importDrawerOpen"
      default-entry="devices"
      @imported="loadAll"
    />
  </div>
</template>

<style scoped>
.devices-page {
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

.mb-alert {
  margin-bottom: 12px;
}

.fail-list {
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
  flex: 1 1 220px;
  max-width: 320px;
}

.filter-select {
  width: 170px;
}

@media (max-width: 640px) {
  .filter-search,
  .filter-select {
    width: 100%;
    max-width: 100%;
    flex: 1 1 100%;
  }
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

.delete-node-notes {
  margin: 4px 0 0;
  padding-left: 18px;
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: 12.5px;
  line-height: 1.5;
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
</style>
