/**
 * 浏览器 ES Module Map 会永久缓存失败的动态 import() URL。
 * 首次加载失败后在重试时追加递增查询参数，确保网络或服务端恢复后可在不整页刷新的前提下重新拉取模块。
 */

export type RetryImportRunner = (
  primary: () => Promise<unknown>,
  specifier: string,
  baseUrl: string,
  dynamicImport?: (url: string) => Promise<unknown>,
) => Promise<unknown>

const failedCounts = new Map<string, number>()

export async function retryableDynamicImport(
  primary: () => Promise<unknown>,
  specifier: string,
  baseUrl: string,
  dynamicImport: (url: string) => Promise<unknown> = (url) =>
    import(/* @vite-ignore */ url) as Promise<unknown>,
): Promise<unknown> {
  const resolvedUrl = new URL(specifier, baseUrl).href
  const priorFailures = failedCounts.get(resolvedUrl) ?? 0

  if (priorFailures === 0) {
    try {
      return await primary()
    } catch (err) {
      failedCounts.set(resolvedUrl, 1)
      throw err
    }
  }

  const sep = resolvedUrl.includes('?') ? '&' : '?'
  const retryUrl = `${resolvedUrl}${sep}_zfrp_retry=${priorFailures}`
  try {
    const mod = await dynamicImport(retryUrl)
    failedCounts.delete(resolvedUrl)
    return mod
  } catch (err) {
    failedCounts.set(resolvedUrl, priorFailures + 1)
    throw err
  }
}

export function resetDynamicImportFailuresForTest(): void {
  failedCounts.clear()
}

export function installDynamicImportRetry(): void {
  const g = globalThis as { __zfrpRetryImport?: RetryImportRunner }
  g.__zfrpRetryImport = retryableDynamicImport
}
