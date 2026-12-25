import { defineStore } from 'pinia'
import { computed, onUnmounted, ref, toValue, watch, type MaybeRefOrGetter } from 'vue'
import { api, ApiError, unwrap, type Schemas } from './client'

export type RealtimeStatus = 'disconnected' | 'connecting' | 'connected' | 'reconnecting'

export type WsServerMessage = Schemas['WsServerMessage']
export type WsClientMessage = Schemas['WsClientMessage']

export interface RealtimeEvent {
  topic: string
  entityId: string
  at: string
  data: unknown
}

export interface RealtimeTopicError {
  topic: string
  code: string
  message: string
}

export type RealtimeEventHandler = (event: RealtimeEvent) => void
export type RealtimeErrorHandler = (error: RealtimeTopicError) => void
export type RealtimeResyncHandler = () => void

const MAX_TOPICS_PER_MSG = 50
const BACKOFF_MS = [1000, 2000, 4000, 8000, 16000, 30000] as const

function buildWsUrl(): string {
  const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${protocol}//${window.location.host}/api/v1/ws`
}

function chunkTopics(topics: string[]): string[][] {
  const chunks: string[][] = []
  for (let i = 0; i < topics.length; i += MAX_TOPICS_PER_MSG) {
    chunks.push(topics.slice(i, i + MAX_TOPICS_PER_MSG))
  }
  return chunks
}

function incrementHandlerRef<T>(
  store: Map<string, Map<T, number>>,
  topic: string,
  handler: T,
) {
  let map = store.get(topic)
  if (!map) {
    map = new Map()
    store.set(topic, map)
  }
  map.set(handler, (map.get(handler) ?? 0) + 1)
}

function decrementHandlerRef<T>(
  store: Map<string, Map<T, number>>,
  topic: string,
  handler: T,
) {
  const map = store.get(topic)
  if (!map) return
  const next = (map.get(handler) ?? 1) - 1
  if (next <= 0) map.delete(handler)
  else map.set(handler, next)
  if (map.size === 0) store.delete(topic)
}

export const useRealtimeStore = defineStore('realtime', () => {
  const status = ref<RealtimeStatus>('disconnected')
  const lastError = ref('')

  let ws: WebSocket | null = null
  let shouldConnect = false
  let ready = false
  let hasConnectedOnce = false
  let reconnectAttempt = 0
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null
  let unauthorizedCb: (() => void) | null = null

  const topicRefCounts = new Map<string, number>()
  const serverSubscribed = new Set<string>()
  const topicListeners = new Map<string, Map<RealtimeEventHandler, number>>()
  const errorListeners = new Map<string, Map<RealtimeErrorHandler, number>>()
  const resyncListeners = new Set<RealtimeResyncHandler>()

  const isConnected = computed(() => status.value === 'connected')

  function setUnauthorizedHandler(cb: (() => void) | null) {
    unauthorizedCb = cb
  }

  function clearReconnectTimer() {
    if (reconnectTimer !== null) {
      clearTimeout(reconnectTimer)
      reconnectTimer = null
    }
  }

  function sendRaw(msg: WsClientMessage) {
    if (!ws || ws.readyState !== WebSocket.OPEN || !ready) return
    ws.send(JSON.stringify(msg))
  }

  function syncSubscriptions() {
    if (!ready || !ws || ws.readyState !== WebSocket.OPEN) return

    const desired = new Set<string>()
    for (const [topic, count] of topicRefCounts.entries()) {
      if (count > 0) desired.add(topic)
    }

    const toSubscribe: string[] = []
    for (const topic of desired) {
      if (!serverSubscribed.has(topic)) toSubscribe.push(topic)
    }

    const toUnsubscribe: string[] = []
    for (const topic of serverSubscribed) {
      if (!desired.has(topic)) toUnsubscribe.push(topic)
    }

    for (const batch of chunkTopics(toUnsubscribe)) {
      sendRaw({ type: 'unsubscribe', topics: batch })
      for (const topic of batch) serverSubscribed.delete(topic)
    }
    for (const batch of chunkTopics(toSubscribe)) {
      sendRaw({ type: 'subscribe', topics: batch })
      for (const topic of batch) serverSubscribed.add(topic)
    }
  }

  function notifyResync() {
    for (const listener of [...resyncListeners]) {
      listener()
    }
  }

  function dispatchTopicError(errInfo: RealtimeTopicError) {
    const exact = errorListeners.get(errInfo.topic)
    if (exact) {
      for (const fn of [...exact.keys()]) fn(errInfo)
    }
    const wildcard = errorListeners.get('*')
    if (wildcard) {
      for (const fn of [...wildcard.keys()]) fn(errInfo)
    }
  }

  function handleMessage(raw: string) {
    let msg: WsServerMessage
    try {
      msg = JSON.parse(raw) as WsServerMessage
    } catch {
      return
    }

    if (msg.type === 'ready') {
      const wasReconnect = hasConnectedOnce
      hasConnectedOnce = true
      ready = true
      reconnectAttempt = 0
      status.value = 'connected'
      lastError.value = ''
      serverSubscribed.clear()
      syncSubscriptions()
      if (wasReconnect) {
        notifyResync()
      }
      return
    }

    if (msg.type === 'resync') {
      notifyResync()
      return
    }

    if (msg.type === 'event' && msg.topic) {
      const event: RealtimeEvent = {
        topic: msg.topic,
        entityId: msg.entity_id ?? '',
        at: msg.at ?? '',
        data: msg.data,
      }
      const exact = topicListeners.get(msg.topic)
      if (exact) {
        for (const fn of [...exact.keys()]) fn(event)
      }
      const wildcard = topicListeners.get('*')
      if (wildcard) {
        for (const fn of [...wildcard.keys()]) fn(event)
      }
      return
    }

    if (msg.type === 'error' && msg.error) {
      const errMsg = msg.error.message || msg.error.code
      lastError.value = errMsg
      if (msg.topic) {
        serverSubscribed.delete(msg.topic)
      }
      dispatchTopicError({
        topic: msg.topic ?? '',
        code: msg.error.code,
        message: errMsg,
      })
    }
  }

  function scheduleReconnect() {
    if (!shouldConnect) {
      status.value = 'disconnected'
      return
    }
    clearReconnectTimer()
    const idx = Math.min(reconnectAttempt, BACKOFF_MS.length - 1)
    const delay = BACKOFF_MS[idx] ?? 30000
    reconnectAttempt += 1
    status.value = 'reconnecting'
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null
      openSocket()
    }, delay)
  }

  async function probeSessionAfterClose(): Promise<boolean> {
    try {
      await unwrap(api.GET('/auth/me'), { skipUnauthorizedRedirect: true })
      return true
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        return false
      }
      return true
    }
  }

  function openSocket() {
    if (!shouldConnect || typeof window === 'undefined') return
    if (ws && (ws.readyState === WebSocket.CONNECTING || ws.readyState === WebSocket.OPEN)) return

    clearReconnectTimer()
    ready = false
    status.value = reconnectAttempt > 0 ? 'reconnecting' : 'connecting'

    const socket = new WebSocket(buildWsUrl())
    let receivedReadyForSocket = false
    ws = socket

    socket.onmessage = (ev) => {
      if (ws !== socket) return
      if (typeof ev.data === 'string') {
        try {
          const parsed = JSON.parse(ev.data) as WsServerMessage
          if (parsed.type === 'ready') {
            receivedReadyForSocket = true
          }
        } catch {
          // handleMessage 统一忽略非法 JSON
        }
        handleMessage(ev.data)
      }
    }

    socket.onerror = () => {
      // close 事件会随后触发，统一处理重连
    }

    socket.onclose = async (ev) => {
      if (ws !== socket) return
      ws = null
      ready = false
      serverSubscribed.clear()

      if (ev.code === 4401) {
        shouldConnect = false
        status.value = 'disconnected'
        lastError.value = '登录状态已失效'
        unauthorizedCb?.()
        return
      }

      if (!shouldConnect) {
        status.value = 'disconnected'
        return
      }

      if (!receivedReadyForSocket) {
        const sessionValid = await probeSessionAfterClose()
        if (!shouldConnect || ws !== null) return
        if (!sessionValid) {
          shouldConnect = false
          status.value = 'disconnected'
          lastError.value = '登录状态已失效'
          unauthorizedCb?.()
          return
        }
      }

      scheduleReconnect()
    }
  }

  function connect() {
    shouldConnect = true
    if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) return
    openSocket()
  }

  function disconnect() {
    shouldConnect = false
    hasConnectedOnce = false
    reconnectAttempt = 0
    clearReconnectTimer()
    ready = false
    serverSubscribed.clear()
    if (ws) {
      const current = ws
      ws = null
      current.close(1000, 'client disconnect')
    }
    status.value = 'disconnected'
  }

  function retainTopics(
    topics: string[],
    handler?: RealtimeEventHandler,
    errorHandler?: RealtimeErrorHandler,
  ): () => void {
    const unique = [...new Set(topics.filter(Boolean))]
    for (const topic of unique) {
      topicRefCounts.set(topic, (topicRefCounts.get(topic) ?? 0) + 1)
      if (handler) {
        incrementHandlerRef(topicListeners, topic, handler)
      }
      if (errorHandler) {
        incrementHandlerRef(errorListeners, topic, errorHandler)
      }
    }
    syncSubscriptions()

    let released = false
    return () => {
      if (released) return
      released = true
      for (const topic of unique) {
        const next = (topicRefCounts.get(topic) ?? 1) - 1
        if (next <= 0) topicRefCounts.delete(topic)
        else topicRefCounts.set(topic, next)
        if (handler) {
          decrementHandlerRef(topicListeners, topic, handler)
        }
        if (errorHandler) {
          decrementHandlerRef(errorListeners, topic, errorHandler)
        }
      }
      syncSubscriptions()
    }
  }

  function onResync(handler: RealtimeResyncHandler): () => void {
    resyncListeners.add(handler)
    return () => {
      resyncListeners.delete(handler)
    }
  }

  return {
    status,
    isConnected,
    lastError,
    connect,
    disconnect,
    retainTopics,
    onResync,
    setUnauthorizedHandler,
  }
})

export interface UseRealtimeOptions {
  onEvent?: RealtimeEventHandler
  onError?: RealtimeErrorHandler
  onResync?: RealtimeResyncHandler
}

/**
 * 在组件生命周期内订阅实时主题，并在组件卸载或主题列表变更时自动清理。
 * 主题列表变化时先保留新主题再释放旧主题，避免相同主题出现短暂退订窗口。
 */
export function useRealtimeSubscription(
  topics: MaybeRefOrGetter<string[]>,
  options: UseRealtimeOptions,
): void {
  const realtime = useRealtimeStore()
  let releaseTopics: (() => void) | null = null

  const stopWatch = watch(
    () => toValue(topics),
    (nextTopics) => {
      const prevRelease = releaseTopics
      releaseTopics = realtime.retainTopics(nextTopics, options.onEvent, options.onError)
      prevRelease?.()
    },
    { immediate: true, deep: true },
  )

  const releaseResync = options.onResync ? realtime.onResync(options.onResync) : null

  onUnmounted(() => {
    stopWatch()
    releaseTopics?.()
    releaseTopics = null
    releaseResync?.()
  })
}
