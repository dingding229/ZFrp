<script setup lang="ts">
import { ArrowLeft, History, Pause, Play, RefreshCw, Search, Trash2, WifiOff } from 'lucide-vue-next'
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
import { computed, nextTick, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ApiError, api, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { useRealtimeStore, useRealtimeSubscription, type UseRealtimeOptions } from '@/api/realtime'
import { CopyButton, EmptyState, ErrorAlert, StatusBadge } from '@/components'
import { formatDateTime } from '@/utils/format'
import { BoundedQueryRunner, DEFAULT_QUERY_TIMEOUT_MS } from './boundedQuery'
import {
  IncompatibleLogProtocolError,
  normalizeLogChunk,
  normalizeLogPage,
  type SessionLogChunk,
} from './logContract'
import {
  createLogSession,
  createSnapshotThrottleMap,
  dispatchLogSessionEvent,
  getLiveDisplayItems,
  isLiveIncomplete,
  type LogDisplayItem,
  type LogSessionEffect,
  type LogSessionEvent,
  type LogSessionState,
} from './logSession'
import VirtualLogViewer, { type LogDisplayLine } from './VirtualLogViewer.vue'

type InstanceItem = Schemas['Instance']
type NodeItem = Schemas['Node']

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
const LOGS_REQUEST_TIMEOUT_MS = DEFAULT_QUERY_TIMEOUT_MS

const route = useRoute()
const router = useRouter()
const realtime = useRealtimeStore()
const historyViewerRef = ref<InstanceType<typeof VirtualLogViewer> | null>(null)

const loadingMeta = ref(false)
const metaError = ref<unknown>(null)
const snapshotRawError = ref<unknown>(null)
const historyRawError = ref<unknown>(null)
const protocolError = ref<unknown>(null)
const subSuspended = ref(false)

const instances = ref<InstanceItem[]>([])
const nodesMap = ref<Record<string, NodeItem>>({})
const selectedInstanceId = ref<string | null>(null)

const levelFilter = ref<string>('all')
const keywordInput = ref('')
const activeKeyword = ref('')
const maxLines = ref<number>(3000)
const autoScroll = ref(true)
const historyAutoScroll = ref(false)
const resetTick = ref(0)
const inspectedLine = ref<LogDisplayLine | null>(null)

let sessionSeq = 1
let metaRefreshTimer: ReturnType<typeof setTimeout> | null = null
let subConfirmTimer: ReturnType<typeof setTimeout> | null = null
let snapshotTimer: ReturnType<typeof setTimeout> | null = null
let initialQueryHandled = false
let unmounted = false

const throttleMap = createSnapshotThrottleMap()

interface RequestControllerEntry {
  controller: AbortController
  timedOut: boolean
  abortedBySession: boolean
}

let pendingRawChunks: Array<{ sessionId: number; chunk: SessionLogChunk }> = []
let overflowDroppedCount = 0
let flushTimer: ReturnType<typeof setTimeout> | null = null
const activeControllers = new Map<string, RequestControllerEntry>()
const makeControllerKey = (sid: number, rid: number) => `${sid}:${rid}`

const sessionState = shallowRef<LogSessionState>(
  createLogSession({
    sessionId: sessionSeq,
    instanceId: null,
    nodeOnline: false,
    levelFilter: levelFilter.value,
    keyword: activeKeyword.value,
    maxLines: maxLines.value,
    connected: realtime.isConnected,
    throttleMap,
  }).session,
)

const selectedInstance = computed(
  () => instances.value.find((item) => item.id === selectedInstanceId.value) ?? null,
)
const selectedNode = computed(() =>
  selectedInstance.value ? (nodesMap.value[selectedInstance.value.node_id] ?? null) : null,
)
const isNodeOffline = computed(() => {
  if (!selectedInstance.value) return false
  return selectedNode.value ? !selectedNode.value.online : selectedInstance.value.state === 'unknown'
})

const expectedLogTopic = computed(() => {
  if (!selectedInstanceId.value || isNodeOffline.value || subSuspended.value) return ''
  return `logs:${selectedInstanceId.value}`
})

const instanceOptions = computed<SelectOption[]>(() =>
  instances.value.map((ins) => {
    const node = nodesMap.value[ins.node_id]
    const onlineText = node ? (node.online ? '在线' : '离线') : ins.state === 'unknown' ? '离线' : '未知'
    return { label: `[${ins.kind}] ${ins.name} · ${ins.node_name}（${onlineText}）`, value: ins.id }
  }),
)

const activeTopics = computed(() => {
  const topics = ['node.changed', 'instance.changed']
  if (expectedLogTopic.value) topics.push(expectedLogTopic.value)
  return topics
})

const subState = computed(() => sessionState.value.subState)
const subErrorDetail = computed(() => sessionState.value.subErrorDetail)
const viewMode = computed(() => sessionState.value.viewMode)
const paused = computed(() => sessionState.value.live.paused)
const pausedNewCount = computed(() => sessionState.value.live.pausedNewCount)
const maxLinesChangedWhilePaused = computed(
  () => sessionState.value.live.maxLinesChangedWhilePaused,
)
const isIncomplete = computed(() => isLiveIncomplete(sessionState.value))
const droppedTotal = computed(() => sessionState.value.live.droppedTotal)
const truncatedAtTop = computed(() => sessionState.value.live.truncatedAtTop)
const windowReplacedNotice = computed(() => sessionState.value.live.windowReplacedNotice)
const snapshotError = computed(() => sessionState.value.sched.lastError)
const isLogsOfflineError = computed(
  () =>
    sessionState.value.sched.lastErrorOffline ||
    (snapshotRawError.value instanceof ApiError && snapshotRawError.value.code === 'node_offline'),
)
const loadingLive = computed(
  () =>
    sessionState.value.live.rows.length === 0 &&
    (sessionState.value.sched.round?.inFlight !== null || subState.value === 'waiting_confirm'),
)
const historyState = computed(() => sessionState.value.history)
const displayItems = computed<LogDisplayItem[]>(() => getLiveDisplayItems(sessionState.value))
const lineCount = computed(() =>
  viewMode.value === 'history'
    ? historyState.value.lineCount
    : displayItems.value.filter((item) => item.kind === 'line').length,
)

const syncBadge = computed(() => {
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
  if (snapshotError.value) {
    return { type: 'warning' as const, text: '实时同步失败，等待重试' }
  }
  if (isIncomplete.value) {
    return { type: 'warning' as const, text: '实时窗口同步中' }
  }
  return { type: 'success' as const, text: '实时流已订阅' }
})

function clearSubConfirmTimer() {
  if (subConfirmTimer !== null) {
    clearTimeout(subConfirmTimer)
    subConfirmTimer = null
  }
}

function clearSnapshotTimer() {
  if (snapshotTimer !== null) {
    clearTimeout(snapshotTimer)
    snapshotTimer = null
  }
}

function armSubConfirmTimer(sid: number) {
  clearSubConfirmTimer()
  if (!expectedLogTopic.value) return
  subConfirmTimer = setTimeout(() => {
    subConfirmTimer = null
    if (!unmounted) dispatchEvent({ type: 'confirm_timeout', sessionId: sid })
  }, SUB_CONFIRM_TIMEOUT_MS)
}

function abortAllRequests() {
  for (const entry of activeControllers.values()) {
    entry.abortedBySession = true
    entry.controller.abort()
  }
  activeControllers.clear()
}

function abortSingleRequest(sid: number, rid: number) {
  const key = makeControllerKey(sid, rid)
  const entry = activeControllers.get(key)
  if (!entry) return
  entry.abortedBySession = true
  entry.controller.abort()
  activeControllers.delete(key)
}

function clearPendingRawChunks() {
  pendingRawChunks = []
  overflowDroppedCount = 0
  if (flushTimer !== null) {
    clearTimeout(flushTimer)
    flushTimer = null
  }
}

function flushPendingChunksForSession(targetSessionId: number) {
  if (flushTimer !== null) {
    clearTimeout(flushTimer)
    flushTimer = null
  }
  if (pendingRawChunks.length === 0 && overflowDroppedCount === 0) return

  const items = pendingRawChunks.filter((item) => item.sessionId === targetSessionId)
  const carryDropped = overflowDroppedCount
  pendingRawChunks = []
  overflowDroppedCount = 0
  if (items.length === 0 || sessionState.value.sessionId !== targetSessionId) return

  const coalesced: SessionLogChunk[] = []
  for (let i = 0; i < items.length; i += 1) {
    const item = items[i]!.chunk
    const dropped = (item.dropped > 0 ? item.dropped : 0) + (i === 0 ? carryDropped : 0)
    const covered = dropped > 0 ? null : item.covered
    const last = coalesced[coalesced.length - 1]
    if (
      last &&
      last.posEpoch === item.posEpoch &&
      last.dropped === 0 &&
      dropped === 0 &&
      last.covered !== null &&
      covered !== null &&
      last.covered.end === covered.start
    ) {
      last.lines.push(...item.lines)
      last.covered = { start: last.covered.start, end: covered.end }
    } else {
      coalesced.push({ posEpoch: item.posEpoch, lines: [...item.lines], dropped, covered })
    }
  }
  for (const chunk of coalesced) {
    if (sessionState.value.sessionId !== targetSessionId) break
    dispatchEvent({ type: 'realtime_chunk', sessionId: targetSessionId, chunk })
  }
}

function applyEffects(effects: LogSessionEffect[]) {
  for (const effect of effects) {
    switch (effect.type) {
      case 'abort_request':
        abortSingleRequest(effect.sessionId, effect.requestId)
        break
      case 'clear_confirm_timeout':
        clearSubConfirmTimer()
        break
      case 'arm_confirm_timeout':
        armSubConfirmTimer(effect.sessionId)
        break
      case 'cancel_snapshot_timer':
        clearSnapshotTimer()
        break
      case 'schedule_snapshot':
        clearSnapshotTimer()
        snapshotTimer = setTimeout(() => {
          snapshotTimer = null
          if (!unmounted) dispatchEvent({ type: 'snapshot_timer_fired', sessionId: effect.sessionId })
        }, effect.delayMs)
        break
      case 'fetch_snapshot':
        void executeLogsGet(effect.sessionId, effect.requestId, 'snapshot', effect.cursor)
        break
      case 'fetch_history_page':
        void executeLogsGet(effect.sessionId, effect.requestId, 'history', effect.cursor)
        break
    }
  }
}

const FLUSH_BEFORE_EVENTS = new Set<LogSessionEvent['type']>([
  'subscribed',
  'subscribe_error',
  'disconnected',
  'node_status_changed',
  'resync',
  'snapshot_timer_fired',
  'retry_snapshot',
  'pause',
  'resume',
  'clear_display',
  'enter_history',
])

function dispatchEvent(event: LogSessionEvent) {
  if (unmounted) return
  if (FLUSH_BEFORE_EVENTS.has(event.type)) {
    flushPendingChunksForSession(event.sessionId)
  }
  const prevWasIncomplete = isLiveIncomplete(sessionState.value)
  const transition = dispatchLogSessionEvent(sessionState.value, event, { throttleMap })
  sessionState.value = transition.session

  const nowComplete = !isLiveIncomplete(sessionState.value)
  if (
    event.type === 'snapshot_success' &&
    prevWasIncomplete &&
    nowComplete &&
    !sessionState.value.live.paused &&
    sessionState.value.sessionId === event.sessionId
  ) {
    autoScroll.value = true
    resetTick.value += 1
  }
  if (transition.prependedHistoryCount > 0) {
    historyViewerRef.value?.preservePrependOffset(transition.prependedHistoryCount)
  }
  applyEffects(transition.effects)
}

function startNewSession(opts?: { alreadySubscribed?: boolean }) {
  clearSubConfirmTimer()
  clearSnapshotTimer()
  abortAllRequests()
  clearPendingRawChunks()
  snapshotRawError.value = null
  historyRawError.value = null
  protocolError.value = null
  autoScroll.value = true

  sessionSeq += 1
  const transition = createLogSession({
    sessionId: sessionSeq,
    instanceId: selectedInstanceId.value,
    nodeOnline: !isNodeOffline.value,
    levelFilter: levelFilter.value,
    keyword: activeKeyword.value,
    maxLines: maxLines.value,
    alreadySubscribed: opts?.alreadySubscribed ?? false,
    connected: realtime.isConnected,
    throttleMap,
  })
  sessionState.value = transition.session
  applyEffects(transition.effects)
}

function isHistoryCursorInvalidError(err: unknown, isOffline: boolean): boolean {
  if (isOffline) return false
  if (err instanceof IncompatibleLogProtocolError) return true
  return err instanceof ApiError && err.status === 422
}

async function executeLogsGet(
  sessionId: number,
  requestId: number,
  mode: 'snapshot' | 'history',
  cursor?: string,
) {
  const session = sessionState.value
  const targetId = session.instanceId
  if (session.sessionId !== sessionId || !targetId) return
  if (mode === 'snapshot' && !session.nodeOnline) return

  const key = makeControllerKey(sessionId, requestId)
  const entry: RequestControllerEntry = {
    controller: new AbortController(),
    timedOut: false,
    abortedBySession: false,
  }
  activeControllers.set(key, entry)
  const timeoutTimer = setTimeout(() => {
    entry.timedOut = true
    entry.controller.abort()
  }, LOGS_REQUEST_TIMEOUT_MS)

  try {
    const raw = await unwrap(
      api.GET('/instances/{id}/logs', {
        params: {
          path: { id: targetId },
          query: {
            limit: 200,
            cursor,
            level:
              session.levelFilter === 'all'
                ? undefined
                : (session.levelFilter as 'trace' | 'debug' | 'info' | 'warn' | 'error'),
            q: session.keyword.trim() || undefined,
          },
        },
        signal: entry.controller.signal,
      }),
    )
    clearTimeout(timeoutTimer)
    if (activeControllers.get(key) === entry) activeControllers.delete(key)
    if (unmounted || entry.abortedBySession || sessionState.value.sessionId !== sessionId) return

    const page = normalizeLogPage(raw)
    protocolError.value = null
    if (mode === 'snapshot') {
      flushPendingChunksForSession(sessionId)
      snapshotRawError.value = null
      dispatchEvent({
        type: 'snapshot_success',
        sessionId,
        requestId,
        posEpoch: page.posEpoch,
        lines: page.lines,
        covered: page.covered,
        nextCursor: page.nextCursor,
      })
    } else {
      historyRawError.value = null
      dispatchEvent({
        type: 'history_page_success',
        sessionId,
        requestId,
        posEpoch: page.posEpoch,
        lines: page.lines,
        covered: page.covered,
        nextCursor: page.nextCursor,
      })
    }
  } catch (err) {
    clearTimeout(timeoutTimer)
    if (activeControllers.get(key) === entry) activeControllers.delete(key)
    if (unmounted || entry.abortedBySession || sessionState.value.sessionId !== sessionId) return

    const isOffline =
      !entry.timedOut && err instanceof ApiError && (err.status === 409 || err.code === 'node_offline')
    const cursorInvalid =
      !entry.timedOut &&
      mode === 'history' &&
      Boolean(cursor) &&
      isHistoryCursorInvalidError(err, isOffline)
    const message = entry.timedOut
      ? '日志请求超时（15 秒），请重试'
      : err instanceof Error
        ? err.message
        : '加载日志失败'
    const errObj = entry.timedOut ? new Error(message) : err

    if (mode === 'snapshot') {
      snapshotRawError.value = errObj
      dispatchEvent({
        type: 'snapshot_failure',
        sessionId,
        requestId,
        message,
        isNodeOffline: isOffline,
      })
    } else {
      historyRawError.value = errObj
      dispatchEvent({
        type: 'history_page_failure',
        sessionId,
        requestId,
        message,
        isNodeOffline: isOffline,
        cursorInvalid,
      })
    }
  }
}

function enqueueRealtimeChunk(rawChunk: unknown) {
  const sid = sessionState.value.sessionId
  if (!sessionState.value.instanceId || !sessionState.value.nodeOnline) return
  let chunk: SessionLogChunk
  try {
    chunk = normalizeLogChunk(rawChunk)
  } catch (err) {
    if (err instanceof IncompatibleLogProtocolError) {
      protocolError.value = err
    }
    return
  }
  protocolError.value = null
  pendingRawChunks.push({ sessionId: sid, chunk })

  let queuedLineCount = 0
  for (const item of pendingRawChunks) queuedLineCount += item.chunk.lines.length
  const cap = sessionState.value.maxLines
  if (queuedLineCount > cap * 2) {
    while (queuedLineCount > cap && pendingRawChunks.length > 1) {
      const removed = pendingRawChunks.shift()!
      queuedLineCount -= removed.chunk.lines.length
      overflowDroppedCount += removed.chunk.lines.length + removed.chunk.dropped
    }
  }

  if (flushTimer === null) {
    flushTimer = setTimeout(() => {
      flushPendingChunksForSession(sessionState.value.sessionId)
    }, 100)
  }
}

function togglePause() {
  const sid = sessionState.value.sessionId
  dispatchEvent({ type: paused.value ? 'resume' : 'pause', sessionId: sid })
}

function clearDisplay() {
  dispatchEvent({ type: 'clear_display', sessionId: sessionState.value.sessionId })
}

function retrySnapshot() {
  snapshotRawError.value = null
  dispatchEvent({ type: 'retry_snapshot', sessionId: sessionState.value.sessionId })
}

function enterHistory() {
  historyRawError.value = null
  dispatchEvent({ type: 'enter_history', sessionId: sessionState.value.sessionId })
}

function exitHistory() {
  historyRawError.value = null
  dispatchEvent({ type: 'exit_history', sessionId: sessionState.value.sessionId })
}

function loadEarlierHistory() {
  historyRawError.value = null
  dispatchEvent({ type: 'load_earlier_history', sessionId: sessionState.value.sessionId })
}

function retryHistory() {
  if (historyState.value.lineCount === 0 && !historyState.value.nextCursor) {
    enterHistory()
  } else {
    loadEarlierHistory()
  }
}

async function retrySubscription() {
  const sid = sessionState.value.sessionId
  const targetInstanceId = selectedInstanceId.value
  if (!targetInstanceId || isNodeOffline.value) return
  subSuspended.value = true
  await nextTick()
  subSuspended.value = false
  if (
    unmounted ||
    sessionState.value.sessionId !== sid ||
    selectedInstanceId.value !== targetInstanceId ||
    isNodeOffline.value
  ) {
    return
  }
  dispatchEvent({ type: 'retry_subscribe', sessionId: sid })
}

function handleFilterOrRefresh() {
  if (!selectedInstanceId.value || isNodeOffline.value) return
  if (subState.value === 'subscribed') {
    startNewSession({ alreadySubscribed: true })
  } else if (subState.value === 'timed_out' || subState.value === 'sub_error') {
    void retrySubscription()
  } else {
    startNewSession({ alreadySubscribed: false })
  }
}

function applySearch() {
  if (keywordInput.value.length > 200) {
    keywordInput.value = keywordInput.value.slice(0, 200)
  }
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
  void router.replace({ query: { ...route.query, instance_id: nextId || undefined } })
}

async function fetchAllNodes(signal: AbortSignal): Promise<NodeItem[]> {
  const all: NodeItem[] = []
  let page = 1
  while (page <= 50) {
    const res = await unwrap(
      api.GET('/nodes', { params: { query: { page, page_size: 100 } }, signal }),
    )
    all.push(...res.items)
    if (all.length >= res.total || res.items.length === 0) break
    page += 1
  }
  return all
}

const metaQuery = new BoundedQueryRunner<{
  instances: InstanceItem[]
  nodesMap: Record<string, NodeItem>
}>({
  timeoutMs: LOGS_REQUEST_TIMEOUT_MS,
  async fetcher(signal) {
    const [insRes, allNodes] = await Promise.all([
      unwrap(api.GET('/instances', { signal })),
      fetchAllNodes(signal).catch((err) => {
        if (isNotImplemented(err)) return [] as NodeItem[]
        throw err
      }),
    ])
    const map: Record<string, NodeItem> = {}
    for (const node of allNodes) map[node.id] = node
    return { instances: insRes.items, nodesMap: map }
  },
  onLoadingChange(val) {
    if (!unmounted) loadingMeta.value = val
  },
  onSuccess(data) {
    if (unmounted) return
    instances.value = data.instances
    nodesMap.value = data.nodesMap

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
  },
  onError(err) {
    if (!unmounted) metaError.value = err
  },
})

function fetchMetadataManual() {
  metaQuery.triggerManual()
}

function scheduleMetadataRefresh() {
  if (metaRefreshTimer !== null) return
  metaRefreshTimer = setTimeout(() => {
    metaRefreshTimer = null
    metaQuery.triggerAuto()
  }, 800)
}

watch(maxLines, (limit) => {
  dispatchEvent({ type: 'set_max_lines', sessionId: sessionState.value.sessionId, maxLines: limit })
})

// 仅实例变化新建会话；节点上下线只通过 node_status_changed 更新实时状态，保留历史列表与游标
watch(selectedInstanceId, () => {
  startNewSession({ alreadySubscribed: false })
})

watch(isNodeOffline, (offline) => {
  dispatchEvent({
    type: 'node_status_changed',
    sessionId: sessionState.value.sessionId,
    online: !offline,
  })
})

watch(
  () => realtime.isConnected,
  (connected, prevConnected) => {
    if (prevConnected && !connected) {
      dispatchEvent({ type: 'disconnected', sessionId: sessionState.value.sessionId })
    }
  },
  { flush: 'sync' },
)

const realtimeOptions: UseRealtimeOptions = {
  onEvent(event) {
    if (event.topic === 'node.changed' || event.topic === 'instance.changed') {
      scheduleMetadataRefresh()
      return
    }
    if (expectedLogTopic.value && event.topic === expectedLogTopic.value && event.data) {
      enqueueRealtimeChunk(event.data)
    }
  },
  onSubscribed(topic) {
    if (!expectedLogTopic.value || topic !== expectedLogTopic.value) return
    dispatchEvent({ type: 'subscribed', sessionId: sessionState.value.sessionId })
  },
  onSubscribeError(topic, err) {
    if (!expectedLogTopic.value || topic !== expectedLogTopic.value) return
    dispatchEvent({
      type: 'subscribe_error',
      sessionId: sessionState.value.sessionId,
      message: err.message || err.code || '日志订阅已结束',
    })
  },
  onResync() {
    scheduleMetadataRefresh()
    if (!selectedInstanceId.value || isNodeOffline.value) return
    dispatchEvent({ type: 'resync', sessionId: sessionState.value.sessionId })
  },
}

useRealtimeSubscription(activeTopics, realtimeOptions)

onMounted(() => {
  fetchMetadataManual()
})

onUnmounted(() => {
  unmounted = true
  metaQuery.dispose()
  clearSubConfirmTimer()
  clearSnapshotTimer()
  abortAllRequests()
  clearPendingRawChunks()
  if (metaRefreshTimer !== null) {
    clearTimeout(metaRefreshTimer)
    metaRefreshTimer = null
  }
})
</script>

<template>
  <section class="instance-logs-panel">
    <ErrorAlert :error="metaError" retryable @retry="fetchMetadataManual" />
    <ErrorAlert :error="protocolError" retryable @retry="handleFilterOrRefresh" />

    <div class="logs-toolbar">
      <div class="logs-toolbar-filters">
        <NSelect
          :value="selectedInstanceId"
          :options="instanceOptions"
          :loading="loadingMeta"
          filterable
          placeholder="选择 frps 或 frpc 实例"
          aria-label="选择实例"
          :input-props="{ 'aria-label': '搜索并选择实例' }"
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
          :maxlength="200"
          placeholder="关键词筛选（不区分大小写，最多 200 字，回车查询）"
          aria-label="关键词筛选"
          class="filter-keyword"
          @keydown.enter="applySearch"
          @clear="handleClearKeyword"
        >
          <template #prefix>
            <NIcon :component="Search" aria-hidden="true" />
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

        <template v-if="viewMode === 'history'">
          <NButton
            size="small"
            :disabled="!historyState.nextCursor || historyState.loading || isNodeOffline || historyState.epochChangedNotice || historyState.cursorInvalidNotice"
            :loading="historyState.loading"
            @click="loadEarlierHistory"
          >
            <template #icon>
              <NIcon :component="History" aria-hidden="true" />
            </template>
            加载更早历史
          </NButton>

          <NButton size="small" type="primary" @click="exitHistory">
            <template #icon>
              <NIcon :component="ArrowLeft" aria-hidden="true" />
            </template>
            回到实时
          </NButton>
        </template>

        <template v-else>
          <NButton
            size="small"
            :disabled="!selectedInstanceId || isNodeOffline"
            @click="enterHistory"
          >
            <template #icon>
              <NIcon :component="History" aria-hidden="true" />
            </template>
            查看历史
          </NButton>

          <NButton
            size="small"
            :type="paused ? 'warning' : 'default'"
            secondary
            :disabled="!selectedInstanceId || isNodeOffline"
            @click="togglePause"
          >
            <template #icon>
              <NIcon :component="paused ? Play : Pause" aria-hidden="true" />
            </template>
            {{ paused ? `继续（+${pausedNewCount}）` : '暂停实时' }}
          </NButton>

          <NButton
            size="small"
            :loading="loadingLive"
            :disabled="!selectedInstanceId || isNodeOffline"
            @click="handleFilterOrRefresh"
          >
            <template #icon>
              <NIcon :component="RefreshCw" aria-hidden="true" />
            </template>
            刷新
          </NButton>

          <NButton size="small" quaternary :disabled="displayItems.length === 0" @click="clearDisplay">
            <template #icon>
              <NIcon :component="Trash2" aria-hidden="true" />
            </template>
            清屏
          </NButton>
        </template>
      </div>
    </div>

    <div class="logs-status-bar">
      <div class="logs-status-left">
        <template v-if="selectedInstance">
          <StatusBadge kind="instance" :value="selectedInstance.state" />
          <StatusBadge v-if="selectedNode" kind="online" :value="selectedNode.online" />
          <NTag size="small" :type="syncBadge.type" :bordered="false">
            {{ syncBadge.text }}
          </NTag>
          <NTag v-if="paused" size="small" type="warning" :bordered="false">
            已暂停，新增 {{ pausedNewCount }} 条实时推送
          </NTag>
          <NTag v-if="viewMode === 'history'" size="small" type="info" :bordered="false">
            独立历史视图（后台实时流继续运行）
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

    <template v-if="viewMode === 'live'">
      <NAlert v-if="paused && maxLinesChangedWhilePaused" type="info" class="truncated-alert">
        已暂停（当前冻结快照沿用原行数上限，新上限 {{ maxLines }} 行将在恢复实时后生效）。
      </NAlert>

      <NAlert v-if="subState === 'waiting_confirm'" type="info" class="truncated-alert">
        已发送日志订阅请求，正在等待设备确认生效…
      </NAlert>

      <NAlert v-else-if="subState === 'timed_out'" type="warning" class="truncated-alert">
        <div class="sub-alert-row">
          <span>等待设备确认日志订阅超时，当前无法确认最新实时日志状态。</span>
          <NButton size="small" type="warning" secondary @click="retrySubscription">重试订阅</NButton>
        </div>
      </NAlert>

      <NAlert v-else-if="subState === 'sub_error'" type="error" class="truncated-alert">
        <div class="sub-alert-row">
          <span>日志订阅已结束或失败：{{ subErrorDetail }}</span>
          <NButton size="small" type="error" secondary @click="retrySubscription">重试订阅</NButton>
        </div>
      </NAlert>

      <NAlert
        v-if="snapshotError && subState === 'subscribed'"
        type="warning"
        class="truncated-alert"
      >
        <div class="sub-alert-row">
          <span>实时窗口同步失败：{{ snapshotError }}</span>
          <NButton size="small" type="warning" secondary @click="retrySnapshot">重新补齐</NButton>
        </div>
      </NAlert>

      <NAlert v-if="windowReplacedNotice || truncatedAtTop" type="info" class="truncated-alert">
        <div class="sub-alert-row">
          <span>
            {{
              windowReplacedNotice
                ? '部分较早日志已与当前窗口无重合，更早的日志请在历史中查看。'
                : `已达到保留行数上限（${maxLines} 行），较早日志已从顶部移除；更早的日志请在历史中查看。`
            }}
          </span>
          <NButton size="small" type="info" secondary @click="enterHistory">查看历史</NButton>
        </div>
      </NAlert>

      <NAlert
        v-if="selectedInstance && (isNodeOffline || isLogsOfflineError)"
        type="warning"
        title="节点当前离线，无法获取实时或历史 frp 日志"
        class="offline-alert"
      >
        <template #icon>
          <NIcon :component="WifiOff" aria-hidden="true" />
        </template>
        frp 运行日志保存在节点设备本地而不上传面板数据库，因此设备离线时无法读取历史日志或订阅实时日志；节点重新上线后将自动恢复查看。您仍可在「节点事件」或「审计日志」中查阅面板保存的记录。
      </NAlert>

      <ErrorAlert
        v-else-if="snapshotRawError && sessionState.live.rows.length === 0"
        :error="snapshotRawError"
        retryable
        @retry="retrySnapshot"
      />
    </template>

    <template v-else>
      <NAlert
        v-if="historyState.epochChangedNotice || historyState.cursorInvalidNotice"
        type="warning"
        class="truncated-alert"
      >
        <div class="sub-alert-row">
          <span>
            {{
              historyState.epochChangedNotice
                ? '设备日志位置代次已变更，已停止继续追加旧历史；请重新打开历史视图查看完整记录。'
                : '当前历史游标已失效，已保留已加载内容；请重新打开历史视图查看最新历史。'
            }}
          </span>
          <NButton size="small" type="warning" secondary @click="enterHistory">重新打开历史</NButton>
        </div>
      </NAlert>

      <NAlert v-if="historyState.trimmedNewest" type="info" class="truncated-alert">
        已达到历史视图保留上限（{{ maxLines }} 行），较新端记录已裁剪；点击「回到实时」可查看当前实时窗口。
      </NAlert>

      <NAlert
        v-if="selectedInstance && (isNodeOffline || historyState.errorOffline)"
        type="warning"
        class="truncated-alert"
      >
        节点当前离线，已保留当前历史记录与游标；节点重新上线后可点击「加载更早历史」继续翻页。
      </NAlert>

      <ErrorAlert
        v-if="historyRawError && !historyState.cursorInvalidNotice && !historyState.errorOffline"
        :error="historyRawError"
        retryable
        @retry="retryHistory"
      />
    </template>

    <EmptyState
      v-if="!loadingMeta && !metaError && instances.length === 0"
      title="暂无 frp 实例"
      description="请先在服务端或设备页面创建 frps / frpc 实例，再在此查看对应运行日志。"
    />

    <VirtualLogViewer
      v-else-if="viewMode === 'live'"
      v-model:auto-scroll="autoScroll"
      :items="displayItems"
      :reset-tick="resetTick"
      :loading="loadingLive"
      :empty-text="
        isNodeOffline || isLogsOfflineError
          ? '设备离线，暂无可显示的日志'
          : subState === 'waiting_confirm'
            ? '等待设备确认订阅后同步日志…'
            : subState === 'timed_out'
              ? '等待订阅确认超时，请重试'
              : subState === 'sub_error'
                ? '日志订阅已结束或失败，请重试'
                : loadingLive
                  ? '正在加载日志…'
                  : '暂无匹配的日志记录'
      "
      @select-line="(line) => (inspectedLine = line)"
    />

    <VirtualLogViewer
      v-else
      ref="historyViewerRef"
      v-model:auto-scroll="historyAutoScroll"
      :items="historyState.displayItems"
      :loading="historyState.loading && historyState.lineCount === 0"
      :empty-text="
        isNodeOffline
          ? '设备离线，暂无更多历史记录'
          : historyState.loading
            ? '正在加载历史日志…'
            : '暂无匹配的历史日志记录'
      "
      @select-line="(line) => (inspectedLine = line)"
    />

    <NModal
      :show="!!inspectedLine"
      preset="card"
      title="日志详情（纯文本）"
      aria-label="日志详情（纯文本）"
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
