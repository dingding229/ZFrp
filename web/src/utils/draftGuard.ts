/**
 * 协调导入草稿状态与未提交表单提醒。
 * 所有状态仅存放在当前内存，绝不写入 localStorage / sessionStorage。
 */

export type ImportSessionStatus = 'none' | 'draft' | 'submitting' | 'uncertain'

type ImportStatusProvider = () => ImportSessionStatus
type DraftChecker = () => boolean

const importProviders = new Set<ImportStatusProvider>()
const draftCheckers = new Set<DraftChecker>()

export function registerImportStatusProvider(provider: ImportStatusProvider): () => void {
  importProviders.add(provider)
  return () => {
    importProviders.delete(provider)
  }
}

export function registerUnsavedDraftChecker(checker: DraftChecker): () => void {
  draftCheckers.add(checker)
  return () => {
    draftCheckers.delete(checker)
  }
}

export function getImportSessionStatus(): ImportSessionStatus {
  let result: ImportSessionStatus = 'none'
  for (const provider of importProviders) {
    const status = provider()
    if (status === 'submitting' || status === 'uncertain') return status
    if (status === 'draft') result = 'draft'
  }
  return result
}

export function hasActiveUnsavedDraft(): boolean {
  if (getImportSessionStatus() !== 'none') return true
  for (const checker of draftCheckers) {
    if (checker()) return true
  }
  return false
}

/** 用于主动退出登录前提示是否存在未保存草稿或待确认导入，退出后由已清除的会话直接放行离开守卫。 */
export function getActiveLeaveGuardMessage(): string | null {
  const status = getImportSessionStatus()
  if (status === 'submitting') {
    return '导入请求正在提交中，此时退出登录可能导致无法确认是否已创建，并立即清空当前内容。确定退出吗？'
  }
  if (status === 'uncertain') {
    return '本次导入结果尚待确认（可能已在面板创建），退出登录将清空当前配置与核对现场。确定退出吗？'
  }
  if (status === 'draft' || hasActiveUnsavedDraft()) {
    return '当前页面有未提交的配置内容，退出登录将立即清空这些内容。确定退出吗？'
  }
  return null
}
