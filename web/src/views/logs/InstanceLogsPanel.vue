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
import { computed, nextTick, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ApiError, api, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { useRealtimeStore, useRealtimeSubscription, type UseRealtimeOptions } from '@/api/realtime'
import { CopyButton, EmptyState, ErrorAlert, StatusBadge } from '@/components'
import { formatDateTime } from '@/utils/format'
import {
  createLogSession,
  dispatchLogSessionEvent,
  type LogDisplayItem,
  type LogSessionEffect,
  type LogSessionEvent,
  type LogSessionState,
  type SessionLogChunk,
} from './logSession'
import VirtualLogViewer, { type LogDisplayLine } from './VirtualLogViewer.vue'

type InstanceItem = Schemas['Instance']
type NodeItem = Schemas['Node']
type LogChunk = Schemas['LogChunk']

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
const HISTORY_REQUEST_TIMEOUT_MS = 15_000

const route = useRoute()
const router = useRouter()
const realtime = useRealtimeStore()
const viewerRef = ref<InstanceType<typeof VirtualLogViewer> | null>(null)

const loadingMeta = ref(false)
const metaError = ref<unknown>(null)
const logsRawError = ref<unknown>(null)
const subSuspended = ref(false)

const instances = ref<InstanceItem[]>([])
const nodesMap = ref<Record<string, NodeItem>>({})
const selectedInstanceId = ref<string | null>(null)

const levelFilter = ref<string>('all')
const keywordInput = ref('')
const activeKeyword = ref('')
const maxLines = ref<number>(3000)
const autoScroll = ref(true)
const resetTick = ref(0)
const inspectedLine = ref<LogDisplayLine | null>(null)

let sessionSeq = 1
let metaFetchSeq = 0
let metaRefreshTimer: ReturnType<typeof setTimeout> | null = null
let subConfirmTimer: ReturnType<typeof setTimeout> | null = null
let initialQueryHandled = false
let unmounted = false

interface HistoryRequestControllerEntry {
  controller: AbortController
  timedOut: boolean
  abortedBySession: boolean
}

// 100ms 高频实时块批处理缓冲（按 sessionId 隔离）
let pendingRawChunks: Array<{ sessionId: number; chunk: SessionLogChunk }> = []
let overflowDroppedCount = 0
let flushTimer: ReturnType<typeof setTimeout> | null = null
const activeControllers = new Map<string, HistoryRequestControllerEntry>()
const makeControllerKey = (sessionId: number, requestId: number) => `${sessionId}:${requestId}`

const sessionState = shallowRef<LogSessionState>(
  createLogSession({
    sessionId: sessionSeq,
    instanceId: null,
    nodeOnline: false,
    levelFilter: levelFilter.value,
    keyword: activeKeyword.value,
    maxLines: maxLines.value,
  }).session,
)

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
  () =>
    sessionState.value.logsErrorOffline ||
    (logsRawError.value instanceof ApiError && logsRawError.value.code === 'node_offline'),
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

const subState = computed(() => sessionState.value.subState)
const subErrorDetail = computed(() => sessionState.value.subErrorDetail)
const paused = computed(() => sessionState.value.paused)
const historyMode = computed(() => sessionState.value.historyMode)
const pausedNewCount = computed(() => sessionState.value.pausedNewCount)
const pausedNeedsResync = computed(() => sessionState.value.gapFillPendingReason !== null)
const historyHeldCount = computed(() => sessionState.value.historyHeldCount)
const droppedTotal = computed(() => sessionState.value.droppedTotal)
const truncatedAtTop = computed(() => sessionState.value.truncatedAtTop)
const nextCursor = computed(() => sessionState.value.nextCursor)
const loadingLogs = computed(() => sessionState.value.loadingLogs)
const loadingMore = computed(() => sessionState.value.loadingMore)
const tailGapWarning = computed(() => sessionState.value.tailGapWarning)
const displayItems = computed<LogDisplayItem[]>(() => sessionState.value.displayItems)

const lineCount = computed(
  () => displayItems.value.filter((item) => item.kind === 'line').length,
)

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

function clearSubConfirmTimer() {
  if (subConfirmTimer !== null) {
    clearTimeout(subConfirmTimer)
    subConfirmTimer = null
  }
}

function armSubConfirmTimer(sid: number) {
  clearSubConfirmTimer()
  if (!expectedLogTopic.value) return
  subConfirmTimer = setTimeout(() => {
    subConfirmTimer = null
    if (unmounted) return
    dispatchEvent({ type: 'confirm_timeout', sessionId: sid })
  }, SUB_CONFIRM_TIMEOUT_MS)
}

function abortAllRequests() {
  for (const entry of activeControllers.values()) {
    entry.abortedBySession = true
    entry.controller.abort()
  }
  activeControllers.clear()
}

function abortSingleRequest(sessionId: number, requestId: number) {
  const key = makeControllerKey(sessionId, requestId)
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
    const extraDropped = i === 0 ? carryDropped : 0
    const dropped = (item.dropped > 0 ? item.dropped : 0) + extraDropped
    const last = coalesced[coalesced.length - 1]
    if (last && dropped === 0) {
      last.lines.push(...item.lines)
    } else {
      coalesced.push({
        lines: [...item.lines],
        dropped,
      })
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
      case 'abort_requests':
        abortAllRequests()
        break
      case 'clear_confirm_timeout':
        clearSubConfirmTimer()
        break
      case 'arm_confirm_timeout':
        armSubConfirmTimer(effect.sessionId)
        break
      case 'fetch_history':
        void executeHistoryFetch(effect)
        break
    }
  }
}

function dispatchEvent(event: LogSessionEvent) {
  if (unmounted) return
  if (
    event.type === 'pause' ||
    event.type === 'resume' ||
    event.type === 'load_earlier' ||
    event.type === 'clear_display'
  ) {
    flushPendingChunksForSession(event.sessionId)
  }
  const prevLen = sessionState.value.displayItems.length
  const transition = dispatchLogSessionEvent(sessionState.value, event)
  sessionState.value = transition.session
  if (
    event.type === 'history_success' &&
    event.kind === 'initial' &&
    sessionState.value.sessionId === event.sessionId
  ) {
    autoScroll.value = true
    resetTick.value += 1
  }
  if (transition.prependedDisplayCount > 0) {
    viewerRef.value?.preservePrependOffset(transition.prependedDisplayCount)
  } else if (
    event.type === 'history_success' &&
    event.kind === 'earlier' &&
    sessionState.value.displayItems.length > prevLen
  ) {
    viewerRef.value?.preservePrependOffset(sessionState.value.displayItems.length - prevLen)
  }
  applyEffects(transition.effects)
}

function startNewSession(opts?: { alreadySubscribed?: boolean }) {
  clearSubConfirmTimer()
  abortAllRequests()
  clearPendingRawChunks()
  logsRawError.value = null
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
  })
  sessionState.value = transition.session
  applyEffects(transition.effects)
}

async function executeHistoryFetch(
  effect: Extract<LogSessionEffect, { type: 'fetch_history' }>,
) {
  const { sessionId, requestId, kind, cursor } = effect
  const session = sessionState.value
  const targetId = session.instanceId
  if (session.sessionId !== sessionId || !targetId || !session.nodeOnline) return

  const key = makeControllerKey(sessionId, requestId)
  const entry: HistoryRequestControllerEntry = {
    controller: new AbortController(),
    timedOut: false,
    abortedBySession: false,
  }
  activeControllers.set(key, entry)
  const timeoutTimer = setTimeout(() => {
    entry.timedOut = true
    entry.controller.abort()
  }, HISTORY_REQUEST_TIMEOUT_MS)

  try {
    const res = await unwrap(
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
    if (activeControllers.get(key) === entry) {
      activeControllers.delete(key)
    }
    if (unmounted || entry.abortedBySession || sessionState.value.sessionId !== sessionId) {
      return
    }
    flushPendingChunksForSession(sessionId)
    if (kind === 'initial' || kind === 'earlier') {
      logsRawError.value = null
    }
    dispatchEvent({
      type: 'history_success',
      sessionId,
      requestId,
      kind,
      lines: res.lines,
      nextCursor: res.next_cursor,
    })
  } catch (err) {
    clearTimeout(timeoutTimer)
    if (activeControllers.get(key) === entry) {
      activeControllers.delete(key)
    }
    // 主动切换会话/取消的请求直接丢弃；请求超时则转成当前请求的失败事件，释放补齐槽并保留缺口
    if (unmounted || entry.abortedBySession || sessionState.value.sessionId !== sessionId) {
      return
    }
    const isOffline = !entry.timedOut && err instanceof ApiError && err.code === 'node_offline'
    const message = entry.timedOut
      ? '历史日志请求超时（15 秒），请重试'
      : err instanceof Error
        ? err.message
        : '加载日志失败'
    if (kind === 'initial' || kind === 'earlier') {
      logsRawError.value = entry.timedOut ? new Error(message) : err
    }
    dispatchEvent({
      type: 'history_failure',
      sessionId,
      requestId,
      kind,
      message,
      isNodeOffline: isOffline,
    })
  }
}

function enqueueRealtimeChunk(chunk: LogChunk) {
  const sid = sessionState.value.sessionId
  if (!sessionState.value.instanceId || !sessionState.value.nodeOnline) return

  pendingRawChunks.push({
    sessionId: sid,
    chunk: {
      lines: Array.isArray(chunk.lines) ? chunk.lines : [],
      dropped: typeof chunk.dropped === 'number' && chunk.dropped > 0 ? chunk.dropped : 0,
    },
  })

  let queuedLineCount = 0
  for (const item of pendingRawChunks) {
    queuedLineCount += item.chunk.lines.length
  }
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
  if (sessionState.value.paused) {
    dispatchEvent({ type: 'resume', sessionId: sid })
  } else {
    dispatchEvent({ type: 'pause', sessionId: sid })
  }
}

function clearDisplay() {
  dispatchEvent({ type: 'clear_display', sessionId: sessionState.value.sessionId })
}

function loadEarlierLogs() {
  dispatchEvent({ type: 'load_earlier', sessionId: sessionState.value.sessionId })
}

function retryGapFill() {
  dispatchEvent({ type: 'retry_gap_fill', sessionId: sessionState.value.sessionId })
}

async function retrySubscription() {
  if (!selectedInstanceId.value || isNodeOffline.value) return
  subSuspended.value = true
  await nextTick()
  subSuspended.value = false
  startNewSession({ alreadySubscribed: false })
}

function handleFilterOrRefresh() {
  if (!selectedInstanceId.value || isNodeOffline.value) return
  if (sessionState.value.subState === 'subscribed') {
    startNewSession({ alreadySubscribed: true })
  } else if (
    sessionState.value.subState === 'timed_out' ||
    sessionState.value.subState === 'sub_error'
  ) {
    void retrySubscription()
  } else {
    startNewSession({ alreadySubscribed: false })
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
    if (seq !== metaFetchSeq || unmounted) return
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
    if (seq !== metaFetchSeq || unmounted) return
    metaError.value = err
  } finally {
    if (seq === metaFetchSeq && !unmounted) {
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

watch(maxLines, (limit) => {
  dispatchEvent({
    type: 'set_max_lines',
    sessionId: sessionState.value.sessionId,
    maxLines: limit,
  })
})

watch(
  [selectedInstanceId, isNodeOffline],
  () => {
    startNewSession({ alreadySubscribed: false })
  },
)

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
    if (expectedLogTopic.value && event.topic === expectedLogTopic.value) {
      const payload = event.data as LogChunk | undefined
      if (payload) enqueueRealtimeChunk(payload)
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
      message: err.message || err.code || '日志订阅失败',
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
  void fetchMetadata()
})

onUnmounted(() => {
  unmounted = true
  clearSubConfirmTimer()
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
          @click="handleFilterOrRefresh"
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
                : `继续（+${pausedNewCount}）`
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

    <NAlert
      v-if="tailGapWarning && subState === 'subscribed' && tailGapWarning.includes('失败')"
      type="warning"
      class="truncated-alert"
    >
      <div class="sub-alert-row">
        <span>{{ tailGapWarning }}</span>
        <NButton size="small" type="warning" secondary @click="retryGapFill">重试补齐</NButton>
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
      v-else-if="logsRawError"
      :error="logsRawError"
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
