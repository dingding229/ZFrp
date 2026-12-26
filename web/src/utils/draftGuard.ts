/**
 * 协调导入草稿状态、未提交表单提醒与强制会话失效跳转（401/4401）。
 * 所有状态仅存放在当前内存，绝不写入 localStorage / sessionStorage。
 */

export type ImportSessionStatus = 'none' | 'draft' | 'submitting' | 'uncertain'

type ImportStatusProvider = () => ImportSessionStatus
type DraftChecker = () => boolean

const importProviders = new Set<ImportStatusProvider>()
const draftCheckers = new Set<DraftChecker>()
let forcedAuthRedirect = false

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

export function setForcedAuthRedirect(active: boolean): void {
  forcedAuthRedirect = active
}

export function isForcedAuthRedirect(): boolean {
  return forcedAuthRedirect
}
