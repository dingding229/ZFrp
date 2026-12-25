import { defineStore } from 'pinia'
import { computed, onUnmounted, ref, toValue, watch, type MaybeRefOrGetter } from 'vue'
import { api, ApiError, createTimeoutSignal, unwrap, type Schemas } from './client'

export type RealtimeStatus = 'disconnected' | 'connecting' | 'connected' | 'reconnecting'

export type WsServerMessage = Schemas['WsServerMessage']
export type WsClientMessage = Schemas['WsClientMessage']
export type WsSubscribeMessage = WsClientMessage
export type WsServerFrame = WsServerMessage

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

export interface SubscribeErrorDetail {
  code: string
  message: string
}

export type RealtimeEventHandler = (event: RealtimeEvent) => void
export type RealtimeErrorHandler = (error: RealtimeTopicError) => void
export type RealtimeSubscribedHandler = (topic: string) => void
export type RealtimeSubscribeErrorHandler = (topic: string, error: SubscribeErrorDetail) => void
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

let requestSeq = 0
function nextRequestId(): string {
  requestSeq += 1
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `sub_${requestSeq}_${crypto.randomUUID().slice(0, 8)}`
  }
  return `sub_${requestSeq}_${Date.now().toString(36)}`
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
  const confirmedTopics = new Set<string>()
  const activeRequestByTopic = new Map<string, string>()

  const topicListeners = new Map<string, Map<RealtimeEventHandler, number>>()
  const errorListeners = new Map<string, Map<RealtimeErrorHandler, number>>()
  const subscribedListeners = new Map<string, Map<RealtimeSubscribedHandler, number>>()
  const subscribeErrorListeners = new Map<string, Map<RealtimeSubscribeErrorHandler, number>>()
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

  function clearSubscriptionState() {
    serverSubscribed.clear()
    confirmedTopics.clear()
    activeRequestByTopic.clear()
  }

  function sendRaw(msg: WsSubscribeMessage) {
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
      for (const topic of batch) {
        serverSubscribed.delete(topic)
        confirmedTopics.delete(topic)
        activeRequestByTopic.delete(topic)
      }
    }
    for (const batch of chunkTopics(toSubscribe)) {
      const requestId = nextRequestId()
      for (const topic of batch) {
        serverSubscribed.add(topic)
        confirmedTopics.delete(topic)
        activeRequestByTopic.set(topic, requestId)
      }
      sendRaw({ type: 'subscribe', request_id: requestId, topics: batch })
    }
  }

  function notifyResync() {
    for (const listener of [...resyncListeners]) {
      listener()
    }
  }

  function dispatchTopicError(errInfo: RealtimeTopicError) {
    if (errInfo.topic) {
      const exact = errorListeners.get(errInfo.topic)
      if (exact) {
        for (const fn of [...exact.keys()]) {
          if (exact.has(fn)) fn(errInfo)
        }
      }
    }
    const wildcard = errorListeners.get('*')
    if (wildcard) {
      for (const fn of [...wildcard.keys()]) {
        if (wildcard.has(fn)) fn(errInfo)
      }
    }
  }

  function dispatchSubscribed(topic: string) {
    const exact = subscribedListeners.get(topic)
    if (!exact) return
    for (const fn of [...exact.keys()]) {
      if (exact.has(fn)) fn(topic)
    }
  }

  function dispatchSubscribeError(topic: string, errDetail: SubscribeErrorDetail) {
    const exact = subscribeErrorListeners.get(topic)
    if (!exact) return
    for (const fn of [...exact.keys()]) {
      if (exact.has(fn)) fn(topic, errDetail)
    }
  }

  function handleMessage(raw: string) {
    let msg: WsServerFrame
    try {
      msg = JSON.parse(raw) as WsServerFrame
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
      clearSubscriptionState()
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

    if (msg.type === 'subscribed') {
      const topic = msg.topic
      if (!topic) return
      const expectedReqId = activeRequestByTopic.get(topic)
      if (!expectedReqId || msg.request_id !== expectedReqId) {
        return
      }
      if ((topicRefCounts.get(topic) ?? 0) <= 0) {
        return
      }
      confirmedTopics.add(topic)
      dispatchSubscribed(topic)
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
        for (const fn of [...exact.keys()]) {
          if (exact.has(fn)) fn(event)
        }
      }
      const wildcard = topicListeners.get('*')
      if (wildcard) {
        for (const fn of [...wildcard.keys()]) {
          if (wildcard.has(fn)) fn(event)
        }
      }
      return
    }

    if (msg.type === 'error' && msg.error) {
      const errDetail: SubscribeErrorDetail = {
        code: msg.error.code,
        message: msg.error.message || msg.error.code,
      }

      if (msg.topic) {
        const expectedReqId = activeRequestByTopic.get(msg.topic)
        if (!expectedReqId || msg.request_id !== expectedReqId) {
          return
        }
        if ((topicRefCounts.get(msg.topic) ?? 0) <= 0) {
          return
        }
        lastError.value = errDetail.message
        confirmedTopics.delete(msg.topic)
        serverSubscribed.delete(msg.topic)
        activeRequestByTopic.delete(msg.topic)
        dispatchSubscribeError(msg.topic, errDetail)
        dispatchTopicError({
          topic: msg.topic,
          code: errDetail.code,
          message: errDetail.message,
        })
        return
      }

      lastError.value = errDetail.message
      dispatchTopicError({
        topic: '',
        code: errDetail.code,
        message: errDetail.message,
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
    const { signal, cleanup } = createTimeoutSignal()
    try {
      await unwrap(api.GET('/auth/me', { signal }), { skipUnauthorizedRedirect: true })
      return true
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        return false
      }
      return true
    } finally {
      cleanup()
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
          const parsed = JSON.parse(ev.data) as WsServerFrame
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
      clearSubscriptionState()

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
    clearSubscriptionState()
    if (ws) {
      const current = ws
      ws = null
      current.close(1000, 'client disconnect')
    }
    status.value = 'disconnected'
  }

  function retainTopics(
    topics: string[],
    handlerOrOptions?: RealtimeEventHandler | UseRealtimeOptions,
    legacyErrorHandler?: RealtimeErrorHandler,
  ): () => void {
    const opts: UseRealtimeOptions =
      typeof handlerOrOptions === 'function'
        ? { onEvent: handlerOrOptions, onError: legacyErrorHandler }
        : (handlerOrOptions ?? {})

    const unique = [...new Set(topics.filter(Boolean))]
    const alreadyConfirmedForNewSubscriber: string[] = []

    for (const topic of unique) {
      const prevCount = topicRefCounts.get(topic) ?? 0
      topicRefCounts.set(topic, prevCount + 1)

      if (opts.onEvent) {
        incrementHandlerRef(topicListeners, topic, opts.onEvent)
      }
      if (opts.onError) {
        incrementHandlerRef(errorListeners, topic, opts.onError)
      }
      if (opts.onSubscribed) {
        incrementHandlerRef(subscribedListeners, topic, opts.onSubscribed)
        if (prevCount > 0 && confirmedTopics.has(topic)) {
          alreadyConfirmedForNewSubscriber.push(topic)
        }
      }
      if (opts.onSubscribeError) {
        incrementHandlerRef(subscribeErrorListeners, topic, opts.onSubscribeError)
      }
    }

    syncSubscriptions()

    let released = false
    for (const topic of alreadyConfirmedForNewSubscriber) {
      if (released) break
      opts.onSubscribed?.(topic)
    }

    return () => {
      if (released) return
      released = true
      for (const topic of unique) {
        const next = (topicRefCounts.get(topic) ?? 1) - 1
        if (next <= 0) {
          topicRefCounts.delete(topic)
          confirmedTopics.delete(topic)
          activeRequestByTopic.delete(topic)
        } else {
          topicRefCounts.set(topic, next)
        }
        if (opts.onEvent) {
          decrementHandlerRef(topicListeners, topic, opts.onEvent)
        }
        if (opts.onError) {
          decrementHandlerRef(errorListeners, topic, opts.onError)
        }
        if (opts.onSubscribed) {
          decrementHandlerRef(subscribedListeners, topic, opts.onSubscribed)
        }
        if (opts.onSubscribeError) {
          decrementHandlerRef(subscribeErrorListeners, topic, opts.onSubscribeError)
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
  onSubscribed?: RealtimeSubscribedHandler
  onSubscribeError?: RealtimeSubscribeErrorHandler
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
      releaseTopics = realtime.retainTopics(nextTopics, options)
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
