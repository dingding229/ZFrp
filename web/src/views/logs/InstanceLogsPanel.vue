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
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { ApiError, api, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { useRealtimeStore, useRealtimeSubscription } from '@/api/realtime'
import { CopyButton, EmptyState, ErrorAlert, StatusBadge } from '@/components'
import { formatDateTime } from '@/utils/format'
import VirtualLogViewer, { type LogDisplayLine } from './VirtualLogViewer.vue'

type InstanceItem = Schemas['Instance']
type NodeItem = Schemas['Node']
type LogLine = Schemas['LogLine']
type LogChunk = Schemas['LogChunk']

const LEVEL_OPTIONS: SelectOption[] = [
  { label: '全部级别', value: 'all' },
  { label: 'TRACE', value: 'trace' },
  { label: 'DEBUG', value: 'debug' },
  { label: 'INFO', value: 'info' },
  { label: 'WARN', value: 'warn' },
  { label: 'ERROR', value: 'error' },
]

const MAX_LINES_OPTIONS: SelectOption[] = [
  { label: '最多 1,000 行', value: 1000 },
  { label: '最多 3,000 行', value: 3000 },
  { label: '最多 5,000 行', value: 5000 },
]

const LEVEL_RANK: Record<string, number> = {
  trace: 0,
  debug: 1,
  info: 2,
  warn: 3,
  warning: 3,
  error: 4,
  err: 4,
  fatal: 5,
}

const route = useRoute()
const realtime = useRealtimeStore()
const viewerRef = ref<InstanceType<typeof VirtualLogViewer> | null>(null)

const loadingMeta = ref(false)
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
const autoScroll = ref(true)

const rawLines = ref<LogDisplayLine[]>([])
const nextCursor = ref<string | null>(null)
const droppedTotal = ref(0)
const pausedBufferedCount = ref(0)
const inspectedLine = ref<LogDisplayLine | null>(null)

let nextSeqId = 1
// 非响应式缓冲队列：高吞吐日志先写入普通数组，再按节流窗口批量合并进视图。
let pendingRealtimeBuffer: LogLine[] = []
let pausedHoldBuffer: LogLine[] = []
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
  if (selectedInstanceId.value && !isNodeOffline.value) {
    topics.push(`logs:${selectedInstanceId.value}`)
  }
  return topics
})

function formatLogTime(value: string | null | undefined): string {
  if (!value) return ''
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return new Intl.DateTimeFormat('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  }).format(date)
}

function toDisplayLine(line: LogLine): LogDisplayLine {
  const id = nextSeqId
  nextSeqId += 1
  return {
    id,
    time: line.time ?? null,
    timeText: formatLogTime(line.time),
    level: line.level ?? '',
    text: line.text,
  }
}

function matchesFilter(line: LogDisplayLine): boolean {
  if (levelFilter.value !== 'all') {
    const minRank = LEVEL_RANK[levelFilter.value] ?? 0
    const lineRank = LEVEL_RANK[(line.level || 'info').toLowerCase()] ?? 2
    if (lineRank < minRank) return false
  }
  const kw = activeKeyword.value.trim().toLowerCase()
  if (kw && !line.text.toLowerCase().includes(kw)) {
    return false
  }
  return true
}

const displayedLines = computed(() => rawLines.value.filter(matchesFilter))

function clearPendingBuffers() {
  pendingRealtimeBuffer = []
  pausedHoldBuffer = []
  pausedBufferedCount.value = 0
  if (flushTimer !== null) {
    clearTimeout(flushTimer)
    flushTimer = null
  }
}

function appendLinesWithCap(incoming: LogLine[]) {
  if (incoming.length === 0) return
  const mapped = incoming.map(toDisplayLine)
  const combined =
    rawLines.value.length + mapped.length > maxLines.value
      ? [...rawLines.value, ...mapped].slice(-maxLines.value)
      : [...rawLines.value, ...mapped]
  rawLines.value = combined
}

function flushRealtimeBuffer() {
  flushTimer = null
  if (pendingRealtimeBuffer.length === 0) return
  const batch = pendingRealtimeBuffer
  pendingRealtimeBuffer = []

  if (paused.value) {
    pausedHoldBuffer.push(...batch)
    if (pausedHoldBuffer.length > maxLines.value) {
      pausedHoldBuffer = pausedHoldBuffer.slice(-maxLines.value)
    }
    pausedBufferedCount.value = pausedHoldBuffer.length
    return
  }

  appendLinesWithCap(batch)
}

function enqueueRealtimeChunk(chunk: LogChunk) {
  if (typeof chunk.dropped === 'number' && chunk.dropped > 0) {
    droppedTotal.value += chunk.dropped
  }
  if (!Array.isArray(chunk.lines) || chunk.lines.length === 0) return
  pendingRealtimeBuffer.push(...chunk.lines)
  if (pendingRealtimeBuffer.length > maxLines.value * 2) {
    pendingRealtimeBuffer = pendingRealtimeBuffer.slice(-maxLines.value)
  }
  if (flushTimer === null) {
    flushTimer = setTimeout(flushRealtimeBuffer, 100)
  }
}

function togglePause() {
  paused.value = !paused.value
  if (!paused.value && pausedHoldBuffer.length > 0) {
    const held = pausedHoldBuffer
    pausedHoldBuffer = []
    pausedBufferedCount.value = 0
    appendLinesWithCap(held)
  }
}

function clearDisplay() {
  rawLines.value = []
  pausedHoldBuffer = []
  pausedBufferedCount.value = 0
  droppedTotal.value = 0
}

async function fetchMetadata() {
  loadingMeta.value = true
  metaError.value = null
  try {
    const [insRes, nodesRes] = await Promise.all([
      unwrap(api.GET('/instances')),
      unwrap(api.GET('/nodes', { params: { query: { page: 1, page_size: 100 } } })).catch((err) => {
        if (isNotImplemented(err)) return { items: [] as NodeItem[] }
        throw err
      }),
    ])
    instances.value = insRes.items
    const map: Record<string, NodeItem> = {}
    for (const node of nodesRes.items) {
      map[node.id] = node
    }
    nodesMap.value = map

    const queryId = typeof route.query.instance_id === 'string' ? route.query.instance_id : ''
    if (queryId && instances.value.some((i) => i.id === queryId)) {
      selectedInstanceId.value = queryId
    } else if (
      !selectedInstanceId.value ||
      !instances.value.some((i) => i.id === selectedInstanceId.value)
    ) {
      const onlineFirst = instances.value.find((i) => nodesMap.value[i.node_id]?.online)
      selectedInstanceId.value = onlineFirst?.id ?? instances.value[0]?.id ?? null
    }
  } catch (err) {
    metaError.value = err
  } finally {
    loadingMeta.value = false
  }
}

async function fetchLatestLogs() {
  const id = selectedInstanceId.value
  if (!id) return
  if (isNodeOffline.value) {
    logsError.value = null
    return
  }

  loadingLogs.value = true
  logsError.value = null
  clearPendingBuffers()
  droppedTotal.value = 0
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
    rawLines.value = res.lines.slice(-maxLines.value).map(toDisplayLine)
    nextCursor.value = res.next_cursor
    autoScroll.value = true
  } catch (err) {
    logsError.value = err
    rawLines.value = []
    nextCursor.value = null
  } finally {
    loadingLogs.value = false
  }
}

async function loadEarlierLogs() {
  const id = selectedInstanceId.value
  const cursor = nextCursor.value
  if (!id || !cursor || loadingMore.value) return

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
    const older = res.lines.map(toDisplayLine)
    nextCursor.value = res.next_cursor
    if (older.length > 0) {
      autoScroll.value = false
      const combined = [...older, ...rawLines.value]
      const capped = combined.length > maxLines.value ? combined.slice(0, maxLines.value) : combined
      rawLines.value = capped
      viewerRef.value?.preservePrependOffset(older.length)
    }
  } catch (err) {
    logsError.value = err
  } finally {
    loadingMore.value = false
  }
}

function applySearch() {
  activeKeyword.value = keywordInput.value
  void fetchLatestLogs()
}

watch(maxLines, (limit) => {
  if (rawLines.value.length > limit) {
    rawLines.value = rawLines.value.slice(-limit)
  }
})

watch(selectedInstanceId, (id) => {
  rawLines.value = []
  nextCursor.value = null
  logsError.value = null
  clearPendingBuffers()
  droppedTotal.value = 0
  if (id) {
    void fetchLatestLogs()
  }
})

watch(isNodeOffline, (offline, prevOffline) => {
  if (prevOffline && !offline && selectedInstanceId.value) {
    void fetchLatestLogs()
  }
})

useRealtimeSubscription(activeTopics, {
  onEvent(event) {
    if (event.topic === 'node.changed' || event.topic === 'instance.changed') {
      void fetchMetadata()
      return
    }
    if (selectedInstanceId.value && event.topic === `logs:${selectedInstanceId.value}`) {
      const payload = event.data as LogChunk | undefined
      if (payload) enqueueRealtimeChunk(payload)
    }
  },
  onResync() {
    void fetchMetadata()
    if (selectedInstanceId.value && !isNodeOffline.value) {
      void fetchLatestLogs()
    }
  },
})

onMounted(() => {
  void fetchMetadata()
})

onUnmounted(() => {
  clearPendingBuffers()
})
</script>

<template>
  <div class="instance-logs-panel">
    <ErrorAlert :error="metaError" retryable @retry="fetchMetadata" />

    <div class="logs-toolbar">
      <div class="logs-toolbar-filters">
        <NSelect
          v-model:value="selectedInstanceId"
          :options="instanceOptions"
          :loading="loadingMeta"
          filterable
          placeholder="选择 frps 或 frpc 实例"
          aria-label="选择实例"
          class="filter-instance"
        />

        <NSelect
          v-model:value="levelFilter"
          :options="LEVEL_OPTIONS"
          aria-label="日志级别"
          class="filter-level"
          @update:value="fetchLatestLogs"
        />

        <NInput
          v-model:value="keywordInput"
          clearable
          placeholder="关键词筛选（按回车查询历史）"
          aria-label="关键词筛选"
          class="filter-keyword"
          @keydown.enter="applySearch"
          @clear="applySearch"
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
          :disabled="!nextCursor || isNodeOffline"
          :loading="loadingMore"
          @click="loadEarlierLogs"
        >
          <template #icon>
            <NIcon :component="History" />
          </template>
          更早日志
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
          {{ paused ? `继续（+${pausedBufferedCount}）` : '暂停实时' }}
        </NButton>

        <NButton
          size="small"
          :loading="loadingLogs"
          :disabled="!selectedInstanceId || isNodeOffline"
          @click="fetchLatestLogs"
        >
          <template #icon>
            <NIcon :component="RefreshCw" />
          </template>
          刷新
        </NButton>

        <NButton size="small" quaternary :disabled="rawLines.length === 0" @click="clearDisplay">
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
          <StatusBadge
            v-if="selectedNode"
            kind="online"
            :value="selectedNode.online"
          />
          <NTag size="small" :bordered="false">
            {{ realtime.isConnected && !isNodeOffline && !paused ? '实时流已订阅' : paused ? '实时追加已暂停' : '未订阅实时流' }}
          </NTag>
        </template>
        <span class="logs-meta-note">
          当前显示 {{ displayedLines.length }} / {{ rawLines.length }} 行（上限 {{ maxLines }} 行，点击任意行可查看详情）
        </span>
      </div>
      <NTag v-if="droppedTotal > 0" type="warning" size="small">
        因限速丢弃 {{ droppedTotal }} 行
      </NTag>
    </div>

    <NAlert
      v-if="selectedInstance && (isNodeOffline || isLogsOfflineError)"
      type="warning"
      title="节点当前离线，无法获取实时或历史 frp 日志"
      class="offline-alert"
    >
      <template #icon>
        <NIcon :component="WifiOff" />
      </template>
      frp 运行日志保存在节点设备本地而不上传面板数据库，因此设备离线时无法读取历史日志或订阅实时日志；节点重新上线后将自动恢复查看。您仍可在「节点与实例事件」或「审计日志」中查阅面板保存的记录。
    </NAlert>

    <ErrorAlert
      v-else-if="logsError"
      :error="logsError"
      retryable
      @retry="fetchLatestLogs"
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
      :lines="displayedLines"
      :loading="loadingLogs"
      :empty-text="
        isNodeOffline || isLogsOfflineError
          ? '设备离线，暂无可显示的日志'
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
        </div>
        <pre class="line-detail-pre mono">{{ inspectedLine.text }}</pre>
        <NSpace justify="end">
          <CopyButton :text="inspectedLine.text" label="复制整行" />
          <NButton @click="inspectedLine = null">关闭</NButton>
        </NSpace>
      </div>
    </NModal>
  </div>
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
  width: 124px;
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

.offline-alert {
  margin-bottom: 4px;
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
