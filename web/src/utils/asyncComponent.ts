import { NModal, NSpin } from 'naive-ui'
import { defineComponent, h, ref, shallowRef, type Component } from 'vue'
import AsyncLoadError from '@/components/AsyncLoadError.vue'

export interface RetryableAsyncOptions {
  /** 弹窗/抽屉类组件设 true，以可见弹窗展示加载态与失败恢复入口。 */
  overlay?: boolean
  label?: string
  reloadPage?: () => void
}

/**
 * 封装带可见错误提示与无缓存重试能力的懒加载组件：
 * - 拒绝的 loader Promise 绝不缓存，点击“重试加载”会重新发起加载，不静默整页刷新；
 * - 通过 expose(Proxy) 向父组件透传内部组件暴露的方法（如 clearSecrets、refresh）。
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
      const innerRef = ref<Record<string, unknown> | null>(null)
      let attemptToken = 0
      let spinnerTimer: ReturnType<typeof setTimeout> | null = null

      function clearSpinnerTimer() {
        if (spinnerTimer !== null) {
          clearTimeout(spinnerTimer)
          spinnerTimer = null
        }
      }

      async function startLoad() {
        const token = ++attemptToken
        loading.value = true
        loadError.value = null
        showSpinner.value = false
        clearSpinnerTimer()
        spinnerTimer = setTimeout(() => {
          if (token === attemptToken && loading.value) {
            showSpinner.value = true
          }
        }, 150)

        try {
          const mod = await loader()
          if (token !== attemptToken) return
          const comp =
            mod && typeof mod === 'object' && 'default' in mod ? mod.default : (mod as Component)
          resolved.value = comp
          loadError.value = null
        } catch (err) {
          if (token !== attemptToken) return
          resolved.value = null
          loadError.value = err
        } finally {
          if (token === attemptToken) {
            clearSpinnerTimer()
            loading.value = false
            showSpinner.value = false
          }
        }
      }

      void startLoad()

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
            onRetry: () => {
              void startLoad()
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
