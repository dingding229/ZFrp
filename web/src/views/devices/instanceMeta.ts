import { api, ApiError, unwrap, type Schemas } from '@/api/client'

export type InstanceWithDeleting = Schemas['Instance'] & {
  deleting_at?: string | null
}

export type OrphanWithDetach = Schemas['OrphanInstance'] & {
  name?: string
  detached_at?: string | null
}

export interface InstanceNameLookup {
  id: string
  kind: 'frps' | 'frpc'
  name: string
}

export const DELETING_TIMEOUT_SECONDS = 120

export function getDeletingAt(inst: Schemas['Instance']): string | null {
  const ext: InstanceWithDeleting = inst
  return ext.deleting_at ?? null
}

export function formatDeletingWait(
  deletingAt: string | null | undefined,
  nowMs = Date.now(),
): { elapsedText: string; timedOut: boolean } {
  if (!deletingAt) {
    return { elapsedText: '正在等待节点确认移除', timedOut: false }
  }
  const startMs = new Date(deletingAt).getTime()
  if (Number.isNaN(startMs)) {
    return { elapsedText: '正在等待节点确认移除', timedOut: false }
  }
  const diffSec = Math.max(0, Math.floor((nowMs - startMs) / 1000))
  let elapsedText: string
  if (diffSec < 60) {
    elapsedText = `已等待 ${diffSec} 秒`
  } else if (diffSec < 3600) {
    elapsedText = `已等待 ${Math.floor(diffSec / 60)} 分钟`
  } else if (diffSec < 86400) {
    elapsedText = `已等待 ${Math.floor(diffSec / 3600)} 小时`
  } else {
    elapsedText = `已等待 ${Math.floor(diffSec / 86400)} 天`
  }
  return {
    elapsedText,
    timedOut: diffSec >= DELETING_TIMEOUT_SECONDS,
  }
}

export function getOrphanName(orphan: Schemas['OrphanInstance']): string {
  const ext: OrphanWithDetach = orphan
  return ext.name?.trim() ?? ''
}

export function getOrphanDetachedAt(orphan: Schemas['OrphanInstance']): string | null {
  const ext: OrphanWithDetach = orphan
  return ext.detached_at ?? null
}

export function formatOrphanRemoveError(err: unknown): unknown {
  if (err instanceof ApiError && err.status === 409 && err.code === 'detached') {
    return new ApiError(err.status, {
      code: err.code,
      fields: err.fields,
      request_id: err.requestId,
      message: '设备已解除管理且尚未重新接入，需先用注册码重新接入设备后才能确认移除此遗留实例。',
    })
  }
  return err
}

export async function detachNodeApi(nodeId: string, confirmName: string): Promise<void> {
  const doRequest = async (): Promise<{ data?: void; error?: unknown; response: Response }> => {
    const response = await fetch(`/api/v1/nodes/${encodeURIComponent(nodeId)}/detach`, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ confirm_name: confirmName }),
    })
    if (response.ok) {
      return { data: undefined, response }
    }
    let errorBody: unknown
    try {
      errorBody = await response.json()
    } catch {
      errorBody = undefined
    }
    return { error: errorBody, response }
  }
  await unwrap(doRequest())
}

export function formatDetachError(
  err: unknown,
  activeInstances: readonly InstanceNameLookup[],
): unknown {
  if (!(err instanceof ApiError)) return err
  if (err.status === 409 && err.code === 'node_online') {
    return new ApiError(err.status, {
      code: err.code,
      fields: err.fields,
      request_id: err.requestId,
      message: '设备当前在线，无需解除管理，请直接在 frps / frpc 列表中删除对应实例。',
    })
  }
  if (err.status === 409 && err.code === 'instances_active') {
    const lookup = new Map(activeInstances.map((item) => [item.id, item]))
    const listed = err.fields
      .map((f) => {
        const hit = lookup.get(f.field)
        return hit ? `${hit.kind}「${hit.name}」（${hit.id}）` : f.field
      })
      .filter(Boolean)
    const detail = listed.length > 0 ? `仍存在的实例：${listed.join('、')}` : '请先删除设备上仍在运行的 frps 或 frpc 实例'
    return new ApiError(err.status, {
      code: err.code,
      fields: err.fields,
      request_id: err.requestId,
      message: `无法解除管理：请先删除尚未发起移除的实例后重试。${detail}`,
    })
  }
  return err
}

// Re-export api untouched only where typed endpoints are missing in schema.d.ts
export { api }
