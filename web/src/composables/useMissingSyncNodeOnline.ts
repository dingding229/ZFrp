import { shallowRef, watch } from 'vue'
import { api, unwrap } from '@/api/client'
import type { SyncBadgeInput } from '@/utils/syncStatus'

/** The node list may be paginated or filtered. Look up only applying rows missing from it. */
export function useMissingSyncNodeOnline(
  getKnown: () => ReadonlyMap<string, boolean>,
  getRows: () => { nodeId: string; sync: SyncBadgeInput }[],
) {
  const extra = shallowRef(new Map<string, boolean>())
  watch([getKnown, getRows], async ([known, rows], _, onCleanup) => {
    const ids = [...new Set(rows
      .filter(({ nodeId, sync }) => sync.status === 'applying' && !known.has(nodeId))
      .map(({ nodeId }) => nodeId))]
    const controller = new AbortController()
    onCleanup(() => controller.abort())
    const cached = new Map<string, boolean>()
    for (const id of ids) {
      const online = extra.value.get(id)
      if (online !== undefined) cached.set(id, online)
    }
    extra.value = cached
    // Bound the number of concurrent requests even when many instances are applying.
    for (let i = 0; i < ids.length && !controller.signal.aborted; i += 6) {
      const batch = await Promise.allSettled(ids.slice(i, i + 6).map((id) => unwrap(api.GET('/nodes/{id}', {
        params: { path: { id } }, signal: controller.signal,
      }))))
      if (controller.signal.aborted) return
      const next = new Map(extra.value)
      for (const result of batch) {
        if (result.status === 'fulfilled') next.set(result.value.id, result.value.online)
      }
      extra.value = next
    }
  }, { immediate: true })
  return (id: string) => getKnown().get(id) ?? extra.value.get(id) ?? null
}
