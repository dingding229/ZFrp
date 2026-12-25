<script setup lang="ts">
import { History, Pause, Play, RefreshCw, Search, Trash2, WifiOff } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NIcon,
  NInput,
  NModal,
  NSelect,
  NSpace,
  NTag,
  type SelectOption,
} from 'naive-ui'
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ApiError, api, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { useRealtimeStore, useRealtimeSubscription, type UseRealtimeOptions } from '@/api/realtime'
import { CopyButton, EmptyState, ErrorAlert, StatusBadge } from '@/components'
import { formatDateTime } from '@/utils/format'
import {
  buildDisplayLines,
  matchesLogFilter,
  mergeHistoryAndRealtime,
  reconcileGapFill,
  type LogDisplayItem,
} from './logHelpers'
import VirtualLogViewer, { type LogDisplayLine } from './VirtualLogViewer.vue'

type InstanceItem = Schemas['Instance']
type NodeItem = Schemas['Node']
type LogChunk = Schemas['LogChunk']
type LogLine = Schemas['LogLine']

type SubState = 'idle' | 'waiting_confirm' | 'subscribed' | 'timed_out' | 'sub_error'

const LEVEL_OPTIONS: SelectOption[] = [
  { label: '全部级别', value: 'all' },
  { label: 'TRACE 及以上', value: 'trace' },
  { label: 'DEBUG 及以上', value: 'debug' },
  { label: 'INFO 及以上', value: 'info' },
  { label: 'WARN 及以上', value: 'warn' },
  { label: '仅 ERROR', value: 'error' },
]

const MAX_LINES_OPTIONS: SelectOption[] = [
  { label: '最多 1,000 行', value: 1000 },
  { label: '最多 3,000 行', value: 3000 },
  { label: '最多 5,000 行', value: 5000 },
]

const SUB_CONFIRM_TIMEOUT_MS = 10_000

const route = useRoute()
const router = useRouter()
const realtime = useRealtimeStore()
const viewerRef = ref<InstanceType<typeof VirtualLogViewer> | null>(null)

const loadingMeta = ref(false)
const subState = ref<SubState>('idle')
const subErrorDetail = ref('')
const subSuspended = ref(false)
const loadingLogs = ref(false)
const loadingMore = ref(false)
const metaError = ref<unknown>(null)
const logsError = ref<unknown>(null)

const instances = ref<InstanceItem[]>([])
const nodesMap = ref<Record<string, NodeItem>>({})
const selectedInstanceId = ref<string | null>(null)

const levelFilter = ref<string>('all')
const keywordInput = ref('')
const activeKeyword = ref('')
const maxLines = ref<number>(3000)
const paused = ref(false)
const historyMode = ref(false)
const autoScroll = ref(true)
const resetTick = ref(0)

const displayItems = ref<LogDisplayItem[]>([])
const nextCursor = ref<string | null>(null)
const truncatedAtTop = ref(false)
const droppedTotal = ref(0)
const pausedBufferedCount = ref(0)
const pausedNeedsResync = ref(false)
const historyHeldCount = ref(0)
const inspectedLine = ref<LogDisplayLine | null>(null)

let nextSeqId = 1
const allocSeq = () => {
  const id = nextSeqId
  nextSeqId += 1
  return id
}

// 竞态控制
let activeQuerySeq = 0
let activeAbortController: AbortController | null = null
let metaFetchSeq = 0
let metaRefreshTimer: ReturnType<typeof setTimeout> | null = null
let subConfirmTimer: ReturnType<typeof setTimeout> | null = null
let gapFillRunning = false
let queuedGapReason: string | null = null
let hasLoadedInitialForSub = false
let loadedForInstanceId: string | null = null
let initialQueryHandled = false

// 非响应式缓冲队列
let pendingRealtimeBuffer: LogLine[] = []
let duringFetchBuffer: Array<Extract<LogDisplayItem, { kind: 'line' }>> = []
let duringGapFillBuffer: Array<Extract<LogDisplayItem, { kind: 'line' }>> = []
let pausedHoldBuffer: Array<Extract<LogDisplayItem, { kind: 'line' }>> = []
let flushTimer: ReturnType<typeof setTimeout> | null = null

const selectedInstance = computed(
  () => instances.value.find((item) => item.id === selectedInstanceId.value) ?? null,
)

const selectedNode = computed(() => {
  const ins = selectedInstance.value
  if (!ins) return null
  return nodesMap.value[ins.node_id] ?? null
})

const isNodeOffline = computed(() => {
  if (!selectedInstance.value) return false
  if (selectedNode.value) return !selectedNode.value.online
  return selectedInstance.value.state === 'unknown'
})

const isLogsOfflineError = computed(
  () => logsError.value instanceof ApiError && logsError.value.code === 'node_offline',
)

const expectedLogTopic = computed(() => {
  if (!selectedInstanceId.value || isNodeOffline.value || subSuspended.value) return ''
  return `logs:${selectedInstanceId.value}`
})

const instanceOptions = computed<SelectOption[]>(() =>
  instances.value.map((ins) => {
    const node = nodesMap.value[ins.node_id]
    const onlineText = node ? (node.online ? '在线' : '离线') : ins.state === 'unknown' ? '离线' : '未知'
    return {
      label: `[${ins.kind}] ${ins.name} · ${ins.node_name}（${onlineText}）`,
      value: ins.id,
    }
  }),
)

const activeTopics = computed(() => {
  const topics = ['node.changed', 'instance.changed']
  if (expectedLogTopic.value) {
    topics.push(expectedLogTopic.value)
  }
  return topics
})

const subscriptionBadge = computed(() => {
  if (!selectedInstanceId.value || isNodeOffline.value) {
    return { type: 'default' as const, text: '未订阅实时流' }
  }
  if (subState.value === 'sub_error') {
    return { type: 'error' as const, text: `订阅失败：${subErrorDetail.value}` }
  }
  if (subState.value === 'timed_out') {
    return { type: 'warning' as const, text: '等待设备订阅确认超时' }
  }
  if (!realtime.isConnected) {
    return {
      type: 'warning' as const,
      text: realtime.status === 'reconnecting' ? '实时连接重连中' : '实时连接初始化中',
    }
  }
  if (subState.value === 'waiting_confirm') {
    return { type: 'info' as const, text: '等待设备确认订阅…' }
  }
  if (paused.value) {
    return { type: 'warning' as const, text: '实时追加已暂停' }
  }
  if (historyMode.value) {
    return { type: 'info' as const, text: `浏览历史中（暂停追加，+${historyHeldCount.value}）` }
  }
  return { type: 'success' as const, text: '实时流已订阅' }
})

const lineCount = computed(
  () => displayItems.value.filter((item) => item.kind === 'line').length,
)

function clearSubConfirmTimer() {
  if (subConfirmTimer !== null) {
    clearTimeout(subConfirmTimer)
    subConfirmTimer = null
  }
}

function armSubConfirmTimer() {
  clearSubConfirmTimer()
  const seq = activeQuerySeq
  const topic = expectedLogTopic.value
  if (!topic) return
  subConfirmTimer = setTimeout(() => {
    subConfirmTimer = null
    if (seq !== activeQuerySeq || topic !== expectedLogTopic.value) return
    if (subState.value === 'waiting_confirm') {
      subState.value = 'timed_out'
    }
  }, SUB_CONFIRM_TIMEOUT_MS)
}

function clearPendingBuffers() {
  pendingRealtimeBuffer = []
  duringFetchBuffer = []
  duringGapFillBuffer = []
  pausedHoldBuffer = []
  pausedBufferedCount.value = 0
  pausedNeedsResync.value = false
  historyHeldCount.value = 0
  queuedGapReason = null
  if (flushTimer !== null) {
    clearTimeout(flushTimer)
    flushTimer = null
  }
}

function appendGapMarker(reason: string) {
  const last = displayItems.value[displayItems.value.length - 1]
  if (last?.kind === 'gap') return
  const next: LogDisplayItem[] = [
    ...displayItems.value,
    {
      kind: 'gap',
      key: `gap:${allocSeq()}`,
      text: `此处有日志未显示（${reason}）`,
    },
  ]
  displayItems.value = next.length > maxLines.value ? next.slice(-maxLines.value) : next
}

function appendFilteredWithCap(incoming: Array<Extract<LogDisplayItem, { kind: 'line' }>>) {
  if (incoming.length === 0) return
  const existingIds = new Set<string>()
  for (const item of displayItems.value) {
    if (item.kind === 'line') existingIds.add(item.lineId)
  }
  const deduped = incoming.filter((item) => !existingIds.has(item.lineId))
  if (deduped.length === 0) return

  let combined: LogDisplayItem[] = [...displayItems.value, ...deduped]
  if (combined.length > maxLines.value) {
    combined = combined.slice(-maxLines.value)
    if (nextCursor.value !== null) {
      nextCursor.value = null
      truncatedAtTop.value = true
    }
  }
  displayItems.value = combined
}

function flushRealtimeBuffer() {
  flushTimer = null
  if (pendingRealtimeBuffer.length === 0) return
  const rawBatch = pendingRealtimeBuffer
  pendingRealtimeBuffer = []

  const annotated = buildDisplayLines(rawBatch)
  const matched = annotated.filter((item) =>
    matchesLogFilter(item.normalizedLevel, item.text, levelFilter.value, activeKeyword.value),
  )
  if (matched.length === 0) return

  // 首次尚未加载历史或正在加载初始历史时，先放入 duringFetchBuffer 待 fetchLatestLogs 按 id 合并
  if (!hasLoadedInitialForSub || loadingLogs.value) {
    duringFetchBuffer.push(...matched)
    if (duringFetchBuffer.length > maxLines.value) {
      duringFetchBuffer = duringFetchBuffer.slice(-maxLines.value)
      queuedGapReason = queuedGapReason ?? '实时缓冲超出上限'
    }
    return
  }

  // 已加载过历史、正在等待重连/再订阅确认或正在执行补齐时，放入 duringGapFillBuffer 待 fetchGapFillLogs 合并
  if (subState.value !== 'subscribed' || gapFillRunning) {
    duringGapFillBuffer.push(...matched)
    if (duringGapFillBuffer.length > maxLines.value) {
      duringGapFillBuffer = duringGapFillBuffer.slice(-maxLines.value)
      queuedGapReason = queuedGapReason ?? '补齐期间实时缓冲超出上限'
    }
    return
  }

  if (paused.value) {
    pausedHoldBuffer.push(...matched)
    if (pausedHoldBuffer.length > maxLines.value) {
      pausedHoldBuffer = pausedHoldBuffer.slice(-maxLines.value)
      pausedNeedsResync.value = true
    }
    pausedBufferedCount.value = pausedHoldBuffer.length
    return
  }

  if (historyMode.value) {
    historyHeldCount.value += matched.length
    return
  }

  appendFilteredWithCap(matched)
}

function enqueueRealtimeChunk(chunk: LogChunk) {
  let dropped = false
  if (typeof chunk.dropped === 'number' && chunk.dropped > 0) {
    droppedTotal.value += chunk.dropped
    dropped = true
  }

  if (Array.isArray(chunk.lines) && chunk.lines.length > 0) {
    pendingRealtimeBuffer.push(...chunk.lines)
    if (pendingRealtimeBuffer.length > maxLines.value * 2) {
      pendingRealtimeBuffer = pendingRealtimeBuffer.slice(-maxLines.value)
      if (paused.value) {
        pausedNeedsResync.value = true
      } else if (!historyMode.value && hasLoadedInitialForSub) {
        requestGapFill('高吞吐缓冲截断')
      }
    }
    if (flushTimer === null) {
      flushTimer = setTimeout(flushRealtimeBuffer, 100)
    }
  }

  if (dropped) {
    if (paused.value) {
      pausedNeedsResync.value = true
    } else if (!historyMode.value && hasLoadedInitialForSub) {
      requestGapFill('实时日志触发限速丢行')
    }
  }
}

function requestGapFill(reason: string) {
  if (subState.value !== 'subscribed' || loadingLogs.value || gapFillRunning) {
    queuedGapReason = queuedGapReason ?? reason
    return
  }
  void fetchGapFillLogs(reason)
}

function togglePause() {
  paused.value = !paused.value
  if (!paused.value) {
    if (pendingRealtimeBuffer.length > 0) {
      flushRealtimeBuffer()
    }
    const held = pausedHoldBuffer
    const needResync = pausedNeedsResync.value
    pausedHoldBuffer = []
    pausedBufferedCount.value = 0
    pausedNeedsResync.value = false

    if (held.length > 0) {
      appendFilteredWithCap(held)
    }
    if (needResync) {
      requestGapFill('暂停期间发生重连或缓冲截断')
    }
  }
}

function clearDisplay() {
  displayItems.value = []
  nextCursor.value = null
  truncatedAtTop.value = false
  pausedHoldBuffer = []
  pausedBufferedCount.value = 0
  pausedNeedsResync.value = false
  historyHeldCount.value = 0
  droppedTotal.value = 0
}

function returnToLatest() {
  historyMode.value = false
  historyHeldCount.value = 0
  if (subState.value === 'subscribed') {
    void fetchLatestLogs()
  } else {
    void retrySubscription()
  }
}

async function fetchAllNodes(): Promise<NodeItem[]> {
  const all: NodeItem[] = []
  let page = 1
  while (page <= 50) {
    const res = await unwrap(api.GET('/nodes', { params: { query: { page, page_size: 100 } } }))
    all.push(...res.items)
    if (all.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return all
}

async function fetchMetadata() {
  const seq = ++metaFetchSeq
  loadingMeta.value = true
  metaError.value = null
  try {
    const [insRes, allNodes] = await Promise.all([
      unwrap(api.GET('/instances')),
      fetchAllNodes().catch((err) => {
        if (isNotImplemented(err)) return [] as NodeItem[]
        throw err
      }),
    ])
    if (seq !== metaFetchSeq) return
    instances.value = insRes.items
    const map: Record<string, NodeItem> = {}
    for (const node of allNodes) {
      map[node.id] = node
    }
    nodesMap.value = map

    const queryId = typeof route.query.instance_id === 'string' ? route.query.instance_id : ''
    if (!initialQueryHandled && queryId && instances.value.some((i) => i.id === queryId)) {
      initialQueryHandled = true
      selectedInstanceId.value = queryId
    } else if (
      !selectedInstanceId.value ||
      !instances.value.some((i) => i.id === selectedInstanceId.value)
    ) {
      initialQueryHandled = true
      const onlineFirst = instances.value.find((i) => nodesMap.value[i.node_id]?.online)
      selectedInstanceId.value = onlineFirst?.id ?? instances.value[0]?.id ?? null
    }
  } catch (err) {
    if (seq !== metaFetchSeq) return
    metaError.value = err
  } finally {
    if (seq === metaFetchSeq) {
      loadingMeta.value = false
    }
  }
}

function scheduleMetadataRefresh() {
  if (metaRefreshTimer !== null) return
  metaRefreshTimer = setTimeout(() => {
    metaRefreshTimer = null
    void fetchMetadata()
  }, 800)
}

function startSubscriptionWait(preserveExistingForReconnect = false) {
  clearSubConfirmTimer()
  activeQuerySeq += 1
  activeAbortController?.abort()
  activeAbortController = null

  const id = selectedInstanceId.value
  loadingMore.value = false
  loadingLogs.value = false
  historyMode.value = false
  historyHeldCount.value = 0
  subErrorDetail.value = ''
  logsError.value = null

  if (!preserveExistingForReconnect) {
    hasLoadedInitialForSub = false
    loadedForInstanceId = id
    displayItems.value = []
    nextCursor.value = null
    truncatedAtTop.value = false
    clearPendingBuffers()
    droppedTotal.value = 0
  }

  if (!id || isNodeOffline.value) {
    subState.value = 'idle'
    return
  }

  subState.value = 'waiting_confirm'
  armSubConfirmTimer()
}

async function retrySubscription() {
  if (!selectedInstanceId.value || isNodeOffline.value) return
  subSuspended.value = true
  await nextTick()
  subSuspended.value = false
  startSubscriptionWait(loadedForInstanceId === selectedInstanceId.value && displayItems.value.length > 0)
}

async function fetchLatestLogs() {
  const seq = activeQuerySeq
  activeAbortController?.abort()
  activeAbortController = null

  const id = selectedInstanceId.value
  if (!id || isNodeOffline.value) return

  const controller = new AbortController()
  activeAbortController = controller
  loadingLogs.value = true
  logsError.value = null

  try {
    const res = await unwrap(
      api.GET('/instances/{id}/logs', {
        params: {
          path: { id },
          query: {
            limit: 200,
            level:
              levelFilter.value === 'all'
                ? undefined
                : (levelFilter.value as 'trace' | 'debug' | 'info' | 'warn' | 'error'),
            q: activeKeyword.value.trim() || undefined,
          },
        },
        signal: controller.signal,
      }),
    )
    if (seq !== activeQuerySeq) return

    if (pendingRealtimeBuffer.length > 0) {
      flushRealtimeBuffer()
    }

    const historyLines = buildDisplayLines(res.lines)
    const filteredHistory = historyLines.filter((item) =>
      matchesLogFilter(item.normalizedLevel, item.text, levelFilter.value, activeKeyword.value),
    )

    const merged = mergeHistoryAndRealtime(filteredHistory, duringFetchBuffer)
    duringFetchBuffer = []
    loadedForInstanceId = id

    const capped = merged.length > maxLines.value ? merged.slice(-maxLines.value) : merged
    displayItems.value = capped
    nextCursor.value = merged.length > maxLines.value ? null : res.next_cursor
    truncatedAtTop.value = merged.length > maxLines.value
    autoScroll.value = true
    resetTick.value += 1
  } catch (err) {
    if (seq !== activeQuerySeq) return
    if (err instanceof Error && err.name === 'AbortError') return
    logsError.value = err
    displayItems.value = []
    nextCursor.value = null
  } finally {
    if (seq === activeQuerySeq) {
      loadingLogs.value = false
      if (activeAbortController === controller) {
        activeAbortController = null
      }
      if (queuedGapReason) {
        const pendingReason = queuedGapReason
        queuedGapReason = null
        void fetchGapFillLogs(pendingReason)
      }
    }
  }
}

async function fetchGapFillLogs(reason: string) {
  const seq = activeQuerySeq
  const id = selectedInstanceId.value
  if (!id || isNodeOffline.value || loadingLogs.value || gapFillRunning) {
    queuedGapReason = queuedGapReason ?? reason
    return
  }

  gapFillRunning = true
  duringGapFillBuffer = []
  try {
    const res = await unwrap(
      api.GET('/instances/{id}/logs', {
        params: {
          path: { id },
          query: {
            limit: 200,
            level:
              levelFilter.value === 'all'
                ? undefined
                : (levelFilter.value as 'trace' | 'debug' | 'info' | 'warn' | 'error'),
            q: activeKeyword.value.trim() || undefined,
          },
        },
      }),
    )
    if (seq !== activeQuerySeq) return

    if (pendingRealtimeBuffer.length > 0) {
      flushRealtimeBuffer()
    }

    const latestLines = buildDisplayLines(res.lines)
    const filteredLatest = latestLines.filter((item) =>
      matchesLogFilter(item.normalizedLevel, item.text, levelFilter.value, activeKeyword.value),
    )

    let reconciled = reconcileGapFill(displayItems.value, filteredLatest, reason, allocSeq)
    if (duringGapFillBuffer.length > 0) {
      const seen = new Set<string>()
      for (const item of reconciled) {
        if (item.kind === 'line') seen.add(item.lineId)
      }
      const extra = duringGapFillBuffer.filter((item) => !seen.has(item.lineId))
      reconciled = [...reconciled, ...extra]
    }
    duringGapFillBuffer = []

    if (reconciled.length > maxLines.value) {
      displayItems.value = reconciled.slice(-maxLines.value)
      if (nextCursor.value !== null) {
        nextCursor.value = null
        truncatedAtTop.value = true
      }
    } else {
      displayItems.value = reconciled
    }
  } catch {
    if (seq !== activeQuerySeq) return
    appendGapMarker(`${reason}，且补齐失败`)
  } finally {
    gapFillRunning = false
    if (seq === activeQuerySeq && queuedGapReason && !paused.value && !historyMode.value) {
      const nextReason = queuedGapReason
      queuedGapReason = null
      void fetchGapFillLogs(nextReason)
    }
  }
}

async function loadEarlierLogs() {
  const seq = activeQuerySeq
  const id = selectedInstanceId.value
  const cursor = nextCursor.value
  if (!id || !cursor || loadingMore.value || loadingLogs.value) return

  historyMode.value = true
  autoScroll.value = false
  loadingMore.value = true
  logsError.value = null

  try {
    const res = await unwrap(
      api.GET('/instances/{id}/logs', {
        params: {
          path: { id },
          query: {
            cursor,
            limit: 200,
            level:
              levelFilter.value === 'all'
                ? undefined
                : (levelFilter.value as 'trace' | 'debug' | 'info' | 'warn' | 'error'),
            q: activeKeyword.value.trim() || undefined,
          },
        },
      }),
    )
    if (seq !== activeQuerySeq) return

    const olderRaw = buildDisplayLines(res.lines)
    const older = olderRaw.filter((item) =>
      matchesLogFilter(item.normalizedLevel, item.text, levelFilter.value, activeKeyword.value),
    )

    const existingIds = new Set<string>()
    for (const item of displayItems.value) {
      if (item.kind === 'line') existingIds.add(item.lineId)
    }
    const dedupedOlder = older.filter((item) => !existingIds.has(item.lineId))

    if (dedupedOlder.length === 0) {
      nextCursor.value = res.next_cursor
      return
    }

    const combined: LogDisplayItem[] = [...dedupedOlder, ...displayItems.value]
    if (combined.length > maxLines.value) {
      displayItems.value = combined.slice(0, maxLines.value)
      if (paused.value) {
        pausedNeedsResync.value = true
      }
    } else {
      displayItems.value = combined
    }
    nextCursor.value = res.next_cursor
    viewerRef.value?.preservePrependOffset(dedupedOlder.length)
  } catch (err) {
    if (seq !== activeQuerySeq) return
    logsError.value = err
  } finally {
    if (seq === activeQuerySeq) {
      loadingMore.value = false
    }
  }
}

function handleFilterOrRefresh() {
  if (subState.value === 'subscribed') {
    historyMode.value = false
    historyHeldCount.value = 0
    void fetchLatestLogs()
  } else {
    void retrySubscription()
  }
}

function applySearch() {
  activeKeyword.value = keywordInput.value
  handleFilterOrRefresh()
}

function handleClearKeyword() {
  keywordInput.value = ''
  activeKeyword.value = ''
  handleFilterOrRefresh()
}

function handleSelectInstance(nextId: string | null) {
  selectedInstanceId.value = nextId
  void router.replace({
    query: {
      ...route.query,
      instance_id: nextId || undefined,
    },
  })
}

watch(maxLines, (limit) => {
  if (displayItems.value.length > limit) {
    displayItems.value = displayItems.value.slice(-limit)
    if (nextCursor.value !== null) {
      nextCursor.value = null
      truncatedAtTop.value = true
    }
  }
})

watch(selectedInstanceId, () => {
  startSubscriptionWait(false)
})

watch(isNodeOffline, (offline, prevOffline) => {
  if (prevOffline && !offline && selectedInstanceId.value) {
    const keepHistory =
      loadedForInstanceId === selectedInstanceId.value && displayItems.value.length > 0
    startSubscriptionWait(keepHistory)
  } else if (!prevOffline && offline) {
    clearSubConfirmTimer()
    subState.value = 'idle'
    activeQuerySeq += 1
    activeAbortController?.abort()
    activeAbortController = null
    loadingLogs.value = false
    loadingMore.value = false
  }
})

const realtimeOptions: UseRealtimeOptions = {
  onEvent(event) {
    if (event.topic === 'node.changed' || event.topic === 'instance.changed') {
      scheduleMetadataRefresh()
      return
    }
    if (expectedLogTopic.value && event.topic === expectedLogTopic.value) {
      const payload = event.data as LogChunk | undefined
      if (payload) enqueueRealtimeChunk(payload)
    }
  },
  onSubscribed(topic) {
    if (!expectedLogTopic.value || topic !== expectedLogTopic.value) return
    clearSubConfirmTimer()
    subState.value = 'subscribed'
    subErrorDetail.value = ''
    if (!hasLoadedInitialForSub) {
      hasLoadedInitialForSub = true
      void fetchLatestLogs()
      return
    }
    // 设备断线重连后再次确认订阅，或 WS 重连重新确认：按 LogLine.id 补齐期间漏行
    if (paused.value) {
      pausedNeedsResync.value = true
    } else if (!historyMode.value) {
      requestGapFill('设备或实时连接重新确认订阅')
    }
  },
  onSubscribeError(topic, err) {
    if (!expectedLogTopic.value || topic !== expectedLogTopic.value) return
    clearSubConfirmTimer()
    subState.value = 'sub_error'
    subErrorDetail.value = err.message || err.code || '日志订阅失败'
  },
  onResync() {
    scheduleMetadataRefresh()
    if (!selectedInstanceId.value || isNodeOffline.value) return
    // 断线重连后等待新的 subscribed 确认，再执行补齐（未确认前先缓存实时行）
    subState.value = 'waiting_confirm'
    armSubConfirmTimer()
  },
}

useRealtimeSubscription(activeTopics, realtimeOptions)

onMounted(() => {
  void fetchMetadata()
})

onUnmounted(() => {
  clearSubConfirmTimer()
  activeAbortController?.abort()
  activeAbortController = null
  if (metaRefreshTimer !== null) {
    clearTimeout(metaRefreshTimer)
    metaRefreshTimer = null
  }
  clearPendingBuffers()
})
</script>

<template>
  <section class="instance-logs-panel">
    <ErrorAlert :error="metaError" retryable @retry="fetchMetadata" />

    <div class="logs-toolbar">
      <div class="logs-toolbar-filters">
        <NSelect
          :value="selectedInstanceId"
          :options="instanceOptions"
          :loading="loadingMeta"
          filterable
          placeholder="选择 frps 或 frpc 实例"
          aria-label="选择实例"
          class="filter-instance"
          @update:value="handleSelectInstance"
        />

        <NSelect
          v-model:value="levelFilter"
          :options="LEVEL_OPTIONS"
          aria-label="日志级别"
          class="filter-level"
          @update:value="handleFilterOrRefresh"
        />

        <NInput
          v-model:value="keywordInput"
          clearable
          placeholder="关键词筛选（不区分大小写，回车查询）"
          aria-label="关键词筛选"
          class="filter-keyword"
          @keydown.enter="applySearch"
          @clear="handleClearKeyword"
        >
          <template #prefix>
            <NIcon :component="Search" />
          </template>
        </NInput>

        <NButton secondary @click="applySearch">筛选</NButton>
      </div>

      <div class="logs-toolbar-actions">
        <NSelect
          v-model:value="maxLines"
          :options="MAX_LINES_OPTIONS"
          aria-label="保留行数上限"
          class="filter-cap"
        />

        <NButton
          size="small"
          :disabled="!nextCursor || isNodeOffline || loadingLogs || subState !== 'subscribed'"
          :loading="loadingMore"
          @click="loadEarlierLogs"
        >
          <template #icon>
            <NIcon :component="History" />
          </template>
          更早日志
        </NButton>

        <NButton
          v-if="historyMode"
          size="small"
          type="primary"
          secondary
          @click="returnToLatest"
        >
          回到最新
        </NButton>

        <NButton
          size="small"
          :type="paused ? 'warning' : 'default'"
          secondary
          :disabled="!selectedInstanceId || isNodeOffline"
          @click="togglePause"
        >
          <template #icon>
            <NIcon :component="paused ? Play : Pause" />
          </template>
          {{
            paused
              ? pausedNeedsResync
                ? '继续并重同步'
                : `继续（+${pausedBufferedCount}）`
              : '暂停实时'
          }}
        </NButton>

        <NButton
          size="small"
          :loading="loadingLogs || subState === 'waiting_confirm'"
          :disabled="!selectedInstanceId || isNodeOffline"
          @click="handleFilterOrRefresh"
        >
          <template #icon>
            <NIcon :component="RefreshCw" />
          </template>
          刷新
        </NButton>

        <NButton size="small" quaternary :disabled="displayItems.length === 0" @click="clearDisplay">
          <template #icon>
            <NIcon :component="Trash2" />
          </template>
          清屏
        </NButton>
      </div>
    </div>

    <div class="logs-status-bar">
      <div class="logs-status-left">
        <template v-if="selectedInstance">
          <StatusBadge kind="instance" :value="selectedInstance.state" />
          <StatusBadge v-if="selectedNode" kind="online" :value="selectedNode.online" />
          <NTag size="small" :type="subscriptionBadge.type" :bordered="false">
            {{ subscriptionBadge.text }}
          </NTag>
        </template>
        <span class="logs-meta-note">
          当前显示 {{ lineCount }} 行（上限 {{ maxLines }} 行，点击任意行可查看详情）
        </span>
      </div>
      <NTag v-if="droppedTotal > 0" type="warning" size="small">
        因限速丢弃 {{ droppedTotal }} 行
      </NTag>
    </div>

    <NAlert v-if="subState === 'waiting_confirm'" type="info" class="truncated-alert">
      已发送日志订阅请求，正在等待设备确认生效后再加载历史日志…
    </NAlert>

    <NAlert v-else-if="subState === 'timed_out'" type="warning" class="truncated-alert">
      <div class="sub-alert-row">
        <span>等待设备确认日志订阅超时，当前无法确定是否已有日志（若确认稍后到达将自动继续加载）。</span>
        <NButton size="small" type="warning" secondary @click="retrySubscription">重试订阅</NButton>
      </div>
    </NAlert>

    <NAlert v-else-if="subState === 'sub_error'" type="error" class="truncated-alert">
      <div class="sub-alert-row">
        <span>日志订阅失败：{{ subErrorDetail }}</span>
        <NButton size="small" type="error" secondary @click="retrySubscription">重试订阅</NButton>
      </div>
    </NAlert>

    <NAlert v-if="truncatedAtTop" type="info" class="truncated-alert">
      已达到保留行数上限（{{ maxLines }} 行），较早日志已从顶部移除；如需重新翻阅更早记录，请点击「刷新」从最新一页开始向前翻页。
    </NAlert>

    <NAlert
      v-if="selectedInstance && (isNodeOffline || isLogsOfflineError)"
      type="warning"
      title="节点当前离线，无法获取实时或历史 frp 日志"
      class="offline-alert"
    >
      <template #icon>
        <NIcon :component="WifiOff" />
      </template>
      frp 运行日志保存在节点设备本地而不上传面板数据库，因此设备离线时无法读取历史日志或订阅实时日志；节点重新上线后将自动恢复查看。您仍可在「节点事件」或「审计日志」中查阅面板保存的记录。
    </NAlert>

    <ErrorAlert
      v-else-if="logsError"
      :error="logsError"
      retryable
      @retry="handleFilterOrRefresh"
    />

    <EmptyState
      v-if="!loadingMeta && !metaError && instances.length === 0"
      title="暂无 frp 实例"
      description="请先在服务端或设备页面创建 frps / frpc 实例，再在此查看对应运行日志。"
    />

    <VirtualLogViewer
      v-else
      ref="viewerRef"
      v-model:auto-scroll="autoScroll"
      :items="displayItems"
      :reset-tick="resetTick"
      :loading="loadingLogs || subState === 'waiting_confirm'"
      :empty-text="
        isNodeOffline || isLogsOfflineError
          ? '设备离线，暂无可显示的日志'
          : subState === 'waiting_confirm'
            ? '等待设备确认订阅后加载历史日志…'
            : subState === 'timed_out'
              ? '等待订阅确认超时，请重试'
              : subState === 'sub_error'
                ? '日志订阅失败，请重试'
                : loadingLogs
                  ? '正在加载日志…'
                  : '暂无匹配的日志记录'
      "
      @select-line="(line) => (inspectedLine = line)"
    />

    <NModal
      :show="!!inspectedLine"
      preset="card"
      title="日志详情（纯文本）"
      style="width: min(640px, calc(100vw - 24px))"
      @update:show="(val) => !val && (inspectedLine = null)"
    >
      <div v-if="inspectedLine" class="line-detail">
        <div class="line-detail-meta">
          <span v-if="inspectedLine.time" class="mono">时间：{{ formatDateTime(inspectedLine.time) }}</span>
          <NTag v-if="inspectedLine.level" size="small">{{ inspectedLine.level.toUpperCase() }}</NTag>
          <span v-else class="mono">无级别（仅在“全部级别”下显示）</span>
        </div>
        <pre class="line-detail-pre mono">{{ inspectedLine.text }}</pre>
        <NSpace justify="end">
          <CopyButton :text="inspectedLine.text" label="复制整行" />
          <NButton @click="inspectedLine = null">关闭</NButton>
        </NSpace>
      </div>
    </NModal>
  </section>
</template>

<style scoped>
.instance-logs-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.logs-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}

.logs-toolbar-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  flex: 1 1 420px;
  min-width: 0;
}

.logs-toolbar-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.filter-instance {
  flex: 1 1 240px;
  min-width: 200px;
}

.filter-level {
  width: 140px;
}

.filter-keyword {
  flex: 1 1 180px;
  min-width: 160px;
}

.filter-cap {
  width: 140px;
}

.logs-status-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 12.5px;
  color: var(--zfrp-text-muted);
}

.logs-status-left {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.logs-meta-note {
  overflow-wrap: anywhere;
}

.offline-alert,
.truncated-alert {
  margin-bottom: 0;
}

.sub-alert-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.line-detail {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.line-detail-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.line-detail-pre {
  margin: 0;
  padding: 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
  white-space: pre-wrap;
  word-break: break-all;
  font-size: 12.5px;
  line-height: 1.6;
  max-height: 50vh;
  overflow: auto;
}

@media (max-width: 767px) {
  .filter-instance,
  .filter-level,
  .filter-keyword,
  .filter-cap {
    width: 100%;
    min-width: 0;
    flex: 1 1 100%;
  }

  .logs-toolbar-actions {
    width: 100%;
  }
}
</style>
