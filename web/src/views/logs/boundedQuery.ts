/**
 * 有界查询控制器：供日志页元数据、节点事件页与审计查询页共用。
 *
 * 规则：
 * - 后台自动刷新（triggerAuto）遇到在途请求时只记 pendingAutoRefresh，不中止在途请求；
 *   当前请求正常结束后立即补查一次。
 * - 用户手动筛选/翻页/刷新/重试（triggerManual）取消前一次在途请求并立即重发。
 * - 每次请求最长 timeoutMs（默认 15,000ms），超时立即中止并回调错误、清除加载态且保留既有数据。
 */
export const DEFAULT_QUERY_TIMEOUT_MS = 15_000

export interface BoundedQueryOptions<T> {
  timeoutMs?: number
  fetcher: (signal: AbortSignal) => Promise<T>
  onLoadingChange: (loading: boolean) => void
  onSuccess: (data: T) => void
  onError: (err: unknown) => void
}

interface ActiveRun {
  controller: AbortController
  timedOut: boolean
  superseded: boolean
}

export class BoundedQueryRunner<T> {
  private readonly timeoutMs: number
  private readonly opts: BoundedQueryOptions<T>
  private active: ActiveRun | null = null
  private pendingAutoRefresh = false
  private disposed = false

  constructor(options: BoundedQueryOptions<T>) {
    this.timeoutMs = options.timeoutMs ?? DEFAULT_QUERY_TIMEOUT_MS
    this.opts = options
  }

  triggerAuto(): void {
    if (this.disposed) return
    if (this.active !== null) {
      this.pendingAutoRefresh = true
      return
    }
    void this.startRun()
  }

  triggerManual(): void {
    if (this.disposed) return
    this.pendingAutoRefresh = false
    if (this.active !== null) {
      this.active.superseded = true
      this.active.controller.abort()
      this.active = null
    }
    void this.startRun()
  }

  dispose(): void {
    this.disposed = true
    this.pendingAutoRefresh = false
    if (this.active !== null) {
      this.active.superseded = true
      this.active.controller.abort()
      this.active = null
    }
  }

  private async startRun(): Promise<void> {
    if (this.disposed) return
    const run: ActiveRun = {
      controller: new AbortController(),
      timedOut: false,
      superseded: false,
    }
    this.active = run
    this.opts.onLoadingChange(true)
    this.opts.onError(null)

    const timer = setTimeout(() => {
      run.timedOut = true
      run.controller.abort()
    }, this.timeoutMs)

    let succeeded = false
    try {
      const data = await this.opts.fetcher(run.controller.signal)
      if (this.disposed || run.superseded || this.active !== run) return
      succeeded = true
      this.opts.onSuccess(data)
    } catch (err) {
      if (this.disposed || run.superseded || this.active !== run) return
      if (run.timedOut) {
        this.opts.onError(new Error(`请求超时（${Math.round(this.timeoutMs / 1000)} 秒），请重试`))
      } else {
        this.opts.onError(err)
      }
    } finally {
      clearTimeout(timer)
      if (!this.disposed && !run.superseded && this.active === run) {
        this.active = null
        this.opts.onLoadingChange(false)
        if (succeeded && this.pendingAutoRefresh) {
          this.pendingAutoRefresh = false
          void this.startRun()
        } else if (!succeeded) {
          this.pendingAutoRefresh = false
        }
      }
    }
  }
}
