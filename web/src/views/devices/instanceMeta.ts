import { api, ApiError, unwrap } from '@/api/client'
export {
  findCascadeDetachFrps,
  type CascadeFrpcInput,
  type CascadeFrpsInput,
} from './detachRules'

export const DELETING_TIMEOUT_SECONDS = 120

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
  await unwrap(
    api.POST('/nodes/{id}/detach', {
      params: { path: { id: nodeId } },
      body: { confirm_name: confirmName },
    }),
  )
}

export function formatDetachError(err: unknown): unknown {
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
    // 后端 error.fields 已逐条指出阻塞解除管理的 frpc、隧道或访问端，保留原字段列表交由 ErrorAlert 逐条展示
    return new ApiError(err.status, {
      code: err.code,
      fields: err.fields,
      request_id: err.requestId,
      message:
        err.fields.length > 0
          ? '无法解除管理：请先处理以下仍存在或有依赖的实例、隧道或访问端：'
          : err.message || '无法解除管理：请先处理阻止解除管理的实例、隧道或访问端。',
    })
  }
  return err
}
