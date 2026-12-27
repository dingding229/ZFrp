import { onScopeDispose, shallowRef, watch } from 'vue'
import { api, unwrap } from '@/api/client'
import type { SyncBadgeInput } from '@/utils/syncStatus'

/** The node list may be paginated or filtered. Look up only applying rows missing from it. */
export function useMissingSyncNodeOnline(
  getKnown: () => ReadonlyMap<string, boolean>,
  getRows: () => { nodeId: string; sync: SyncBadgeInput }[],
) {
  const extra = shallowRef(new Map<string, boolean>())
  let active: { ids: Set<string>; controller: AbortController; dirty: boolean } | undefined
  onScopeDispose(() => active?.controller.abort())

  watch([getKnown, getRows], async ([known, rows]) => {
    const ids = new Set(rows
      .filter(({ nodeId, sync }) => sync.status === 'applying' && !known.has(nodeId))
      .map(({ nodeId }) => nodeId))
    if (active && ids.size === active.ids.size && [...ids].every((id) => active?.ids.has(id))) {
      // 一轮未结束时，同一批节点的刷新只排一次补查。
      active.dirty = true
      return
    }
    active?.controller.abort()
    active = undefined
    extra.value = new Map([...extra.value].filter(([id]) => ids.has(id)))
    if (!ids.size) return

    const request = { ids, controller: new AbortController(), dirty: false }
    active = request
    const { signal } = request.controller
    const pending = [...ids]
    do {
      request.dirty = false
      // Bound the number of concurrent requests even when many instances are applying.
      for (let i = 0; i < pending.length; i += 6) {
        const batchIds = pending.slice(i, i + 6)
        const results = await Promise.allSettled(batchIds.map((id) => unwrap(api.GET('/nodes/{id}', {
          params: { path: { id } }, signal,
        }))))
        if (signal.aborted) return
        const next = new Map(extra.value)
        results.forEach((result, index) => {
          const id = batchIds[index]!
          if (result.status === 'fulfilled') next.set(id, result.value.online)
          else next.delete(id)
        })
        extra.value = next
      }
    } while (request.dirty)
    active = undefined
  }, { immediate: true })
  return (id: string) => getKnown().get(id) ?? extra.value.get(id) ?? null
}
