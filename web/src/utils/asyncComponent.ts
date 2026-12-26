import { NModal, NSpin } from 'naive-ui'
import { defineComponent, h, onUnmounted, ref, shallowRef, type Component } from 'vue'
import AsyncLoadError from '@/components/AsyncLoadError.vue'
import { hasActiveUnsavedDraft } from '@/utils/draftGuard'

export interface RetryableAsyncOptions {
  /** 弹窗/抽屉类组件设 true，以可见弹窗展示加载态与失败恢复入口。 */
  overlay?: boolean
  label?: string
  reloadPage?: () => void
}

/**
 * 封装带可见错误提示与一次原地重试能力的懒加载组件：
 * - 拒绝的 loader Promise 绝不缓存；
 * - 保留一次原地重试；若重试仍失败，则隐藏同一重试按钮，改由用户决定是否刷新页面；
 * - 卸载时清理定时器并丢弃迟到的加载结果。
 */
export function defineRetryableAsyncComponent<T extends Component>(
  loader: () => Promise<T | { default: T }>,
  options: RetryableAsyncOptions = {},
): T {
  const overlay = options.overlay ?? false
  const label = options.label ?? '页面组件'
  const reloadPage = options.reloadPage ?? (() => window.location.reload())

  return defineComponent({
    name: 'RetryableAsyncComponent',
    inheritAttrs: false,
    setup(_props, { attrs, slots, expose }) {
      const resolved = shallowRef<Component | null>(null)
      const loading = ref(false)
      const showSpinner = ref(false)
      const loadError = ref<unknown>(null)
      const retryAttempted = ref(false)
      const innerRef = ref<Record<string, unknown> | null>(null)
      let attemptToken = 0
      let disposed = false
      let spinnerTimer: ReturnType<typeof setTimeout> | null = null

      function clearSpinnerTimer() {
        if (spinnerTimer !== null) {
          clearTimeout(spinnerTimer)
          spinnerTimer = null
        }
      }

      async function startLoad(isRetry = false) {
        if (disposed) return
        if (isRetry) {
          retryAttempted.value = true
        }
        const token = ++attemptToken
        loading.value = true
        loadError.value = null
        showSpinner.value = false
        clearSpinnerTimer()
        spinnerTimer = setTimeout(() => {
          if (!disposed && token === attemptToken && loading.value) {
            showSpinner.value = true
          }
        }, 150)

        try {
          const mod = await loader()
          if (disposed || token !== attemptToken) return
          const comp =
            mod && typeof mod === 'object' && 'default' in mod ? mod.default : (mod as Component)
          resolved.value = comp
          loadError.value = null
        } catch (err) {
          if (disposed || token !== attemptToken) return
          resolved.value = null
          loadError.value = err
        } finally {
          if (!disposed && token === attemptToken) {
            clearSpinnerTimer()
            loading.value = false
            showSpinner.value = false
          }
        }
      }

      void startLoad(false)

      onUnmounted(() => {
        disposed = true
        attemptToken += 1
        clearSpinnerTimer()
      })

      function callInner(method: string, ...args: unknown[]): unknown {
        const target = innerRef.value
        const fn = target?.[method]
        if (typeof fn === 'function') {
          return (fn as (...callArgs: unknown[]) => unknown).apply(target, args)
        }
        return undefined
      }

      expose({
        clearSecrets: (...args: unknown[]) => callInner('clearSecrets', ...args),
        clearUnsubmittedSecrets: (...args: unknown[]) =>
          callInner('clearUnsubmittedSecrets', ...args),
        getLeaveGuardMessage: (...args: unknown[]) => callInner('getLeaveGuardMessage', ...args),
        refresh: (...args: unknown[]) => callInner('refresh', ...args),
        refreshChannels: (...args: unknown[]) => callInner('refreshChannels', ...args),
        insertOrRefreshJob: (...args: unknown[]) => callInner('insertOrRefreshJob', ...args),
      })

      return () => {
        if (resolved.value) {
          return h(resolved.value, { ...attrs, ref: innerRef }, slots)
        }

        const isShown = attrs.show !== false
        if (overlay && !isShown) {
          return null
        }

        if (loadError.value) {
          const detail =
            loadError.value instanceof Error
              ? loadError.value.message
              : String(loadError.value ?? '')
          return h(AsyncLoadError, {
            overlay,
            label,
            detail,
            allowRetry: !retryAttempted.value,
            hasDraft: hasActiveUnsavedDraft(),
            onRetry: () => {
              if (!retryAttempted.value) {
                void startLoad(true)
              }
            },
            onReload: reloadPage,
            onClose: () => {
              const handler = attrs['onUpdate:show'] as ((v: boolean) => void) | undefined
              handler?.(false)
            },
          })
        }

        if (loading.value && showSpinner.value) {
          if (overlay) {
            return h(
              NModal,
              {
                show: true,
                preset: 'card',
                title: `正在加载${label}…`,
                style: 'width: min(360px, 90vw)',
                onUpdateShow: (v: boolean) => {
                  if (!v) {
                    const handler = attrs['onUpdate:show'] as ((val: boolean) => void) | undefined
                    handler?.(false)
                  }
                },
              },
              {
                default: () =>
                  h(
                    'div',
                    { style: 'display:flex;justify-content:center;padding:20px 0;' },
                    [h(NSpin, { description: '正在加载组件…' })],
                  ),
              },
            )
          }
          return h(
            'div',
            { style: 'display:flex;justify-content:center;padding:24px 0;' },
            [h(NSpin, { description: '正在加载组件…' })],
          )
        }

        return null
      }
    },
  }) as unknown as T
}
