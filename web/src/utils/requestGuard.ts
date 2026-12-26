/**
 * 请求序号校验、缓存过期标记与事件合并调度工具。
 * 用于多数据源并发加载时隔离旧响应，并在页面卸载后阻断后续链路查询。
 */

export interface VersionedChannel {
  /** 开启一次新请求并递增序号，返回本次请求令牌；已销毁时返回 -1。 */
  begin(): number
  /** 判断令牌是否仍为最新且通道未销毁，写入状态前必须校验。 */
  isCurrent(token: number): boolean
  /** 使此前所有在途请求失效。 */
  invalidate(): void
  /** 组件卸载时销毁通道，后续 begin 与 isCurrent 均不再放行。 */
  dispose(): void
  isDisposed(): boolean
}

export function createVersionedChannel(): VersionedChannel {
  let seq = 0
  let disposed = false

  return {
    begin(): number {
      seq += 1
      if (disposed) return -1
      return seq
    },
    isCurrent(token: number): boolean {
      return !disposed && token > 0 && token === seq
    },
    invalidate(): void {
      seq += 1
    },
    dispose(): void {
      disposed = true
      seq += 1
    },
    isDisposed(): boolean {
      return disposed
    },
  }
}

export interface StaleAttempt {
  token: number
  isCurrent(): boolean
  /** 仅在令牌有效且请求期间未再次被标脏时清除 stale；成功即记为已加载。 */
  markSucceeded(): boolean
  /** 仅在令牌有效时标记/保留 stale 状态（失败不清除过期标记）。 */
  markFailed(): boolean
}

export interface StaleResource {
  markStale(): void
  begin(): StaleAttempt
  isStale(): boolean
  isLoaded(): boolean
  needsRefresh(): boolean
  invalidate(): void
  dispose(): void
  isDisposed(): boolean
}

export function createStaleResource(onStateChange?: (stale: boolean) => void): StaleResource {
  const channel = createVersionedChannel()
  let stale = false
  let loaded = false
  let staleRevision = 0

  function notify() {
    onStateChange?.(stale)
  }

  return {
    markStale(): void {
      if (channel.isDisposed()) return
      stale = true
      staleRevision += 1
      notify()
    },
    begin(): StaleAttempt {
      const token = channel.begin()
      const startStaleRevision = staleRevision
      return {
        token,
        isCurrent(): boolean {
          return channel.isCurrent(token)
        },
        markSucceeded(): boolean {
          if (!channel.isCurrent(token)) return false
          loaded = true
          if (staleRevision === startStaleRevision) {
            stale = false
          }
          notify()
          return true
        },
        markFailed(): boolean {
          if (!channel.isCurrent(token)) return false
          stale = true
          notify()
          return true
        },
      }
    },
    isStale(): boolean {
      return stale
    },
    isLoaded(): boolean {
      return loaded
    },
    needsRefresh(): boolean {
      return !channel.isDisposed() && (!loaded || stale)
    },
    invalidate(): void {
      channel.invalidate()
    },
    dispose(): void {
      channel.dispose()
    },
    isDisposed(): boolean {
      return channel.isDisposed()
    },
  }
}

export interface CoalescedTopicScheduler {
  schedule(topic: string): void
  flushNow(): void
  cancelPending(): void
  dispose(): void
}

/**
 * 合并短时间内的实时主题推送（默认防抖 250ms、最长等待 1500ms），
 * 在组件卸载后不再触发回调。
 */
export function createCoalescedScheduler(
  onFlush: (topics: Set<string>) => void,
  options: { debounceMs?: number; maxWaitMs?: number } = {},
): CoalescedTopicScheduler {
  const debounceMs = options.debounceMs ?? 250
  const maxWaitMs = options.maxWaitMs ?? 1500
  const pendingTopics = new Set<string>()
  let timer: ReturnType<typeof setTimeout> | null = null
  let windowStart: number | null = null
  let disposed = false

  function clearTimer() {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
  }

  function flushNow() {
    clearTimer()
    windowStart = null
    if (disposed) {
      pendingTopics.clear()
      return
    }
    const topics = new Set(pendingTopics)
    pendingTopics.clear()
    if (topics.size > 0) {
      onFlush(topics)
    }
  }

  function schedule(topic: string) {
    if (disposed) return
    pendingTopics.add(topic)
    const now = Date.now()
    if (windowStart === null) {
      windowStart = now
    }
    const elapsed = now - windowStart
    if (elapsed >= maxWaitMs) {
      flushNow()
      return
    }
    clearTimer()
    const delay = Math.min(debounceMs, Math.max(0, maxWaitMs - elapsed))
    timer = setTimeout(flushNow, delay)
  }

  function cancelPending() {
    clearTimer()
    windowStart = null
    pendingTopics.clear()
  }

  function dispose() {
    disposed = true
    cancelPending()
  }

  return {
    schedule,
    flushNow,
    cancelPending,
    dispose,
  }
}
