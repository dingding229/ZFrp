const activeTokens = new Set<symbol>()

export interface UnauthorizedSuspensionHandle {
  readonly active: boolean
  release: () => void
}

/**
 * 取得一个可重复释放的「暂停 401 自动登出与跳转」句柄。
 * 多个持有者互不干扰；只有全部句柄都释放后才恢复全局自动跳转。
 */
export function acquireUnauthorizedSuspension(): UnauthorizedSuspensionHandle {
  const token = Symbol('unauthorized-suspension')
  activeTokens.add(token)
  return {
    get active() {
      return activeTokens.has(token)
    },
    release() {
      activeTokens.delete(token)
    },
  }
}

export function isUnauthorizedRedirectSuspended(): boolean {
  return activeTokens.size > 0
}
