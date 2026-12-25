import { useDialog } from 'naive-ui'

export interface ConfirmOptions {
  title: string
  content: string
  confirmText?: string
  cancelText?: string
  danger?: boolean
}

/**
 * 封装 Naive UI useDialog 的 Promise 确认框。
 * 必须在 NDialogProvider 内部（如页面组件 setup）调用。
 */
export function useConfirm() {
  const dialog = useDialog()

  return function confirm(options: ConfirmOptions): Promise<boolean> {
    return new Promise((resolve) => {
      let settled = false
      const settle = (value: boolean) => {
        if (settled) return
        settled = true
        resolve(value)
      }

      const method = options.danger ? dialog.error : dialog.warning
      method({
        title: options.title,
        content: options.content,
        positiveText: options.confirmText ?? '确认',
        negativeText: options.cancelText ?? '取消',
        onPositiveClick: () => {
          settle(true)
        },
        onNegativeClick: () => {
          settle(false)
        },
        onClose: () => {
          settle(false)
        },
        onAfterLeave: () => {
          settle(false)
        },
      })
    })
  }
}
