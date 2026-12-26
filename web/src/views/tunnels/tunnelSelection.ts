export interface SelectableFrpc {
  id: string
  name: string
  instance: {
    deleting?: boolean
  }
}

export interface FrpcSelectionResult {
  frpcId: string
  deletingDefaultMessage: string | null
}

/**
 * 计算新建隧道时的初始 frpc_id 与不可用提示：
 * - 若已指定 defaultFrpcId：
 *   - 正在删除：保留 frpcId 为空由用户自选（不自动改选另一台），返回提示文本；
 *   - 可用：直接选中；
 *   - 已不在列表中：若 currentFrpcId 仍可用则保留，否则留空并提示原连接不可用。
 * - 若未指定 defaultFrpcId：仅在可用（非 deleting）项中保留或预选第一项。
 */
export function resolveInitialFrpcSelection(
  frpcList: readonly SelectableFrpc[],
  defaultFrpcId?: string,
  currentFrpcId?: string,
): FrpcSelectionResult {
  const usable = frpcList.filter((c) => !c.instance.deleting)
  const usableIds = new Set(usable.map((c) => c.id))

  if (currentFrpcId && usableIds.has(currentFrpcId)) {
    return { frpcId: currentFrpcId, deletingDefaultMessage: null }
  }

  if (defaultFrpcId) {
    const hit = frpcList.find((c) => c.id === defaultFrpcId)
    if (hit && !hit.instance.deleting) {
      return { frpcId: hit.id, deletingDefaultMessage: null }
    }
    if (hit?.instance.deleting) {
      return {
        frpcId: '',
        deletingDefaultMessage: `所属 frpc 连接「${hit.name}」正在删除中，无法为其新建隧道，请改选其他可用连接`,
      }
    }
    return {
      frpcId: '',
      deletingDefaultMessage: '原默认 frpc 连接已不可用，请手动选择其他可用连接',
    }
  }

  return {
    frpcId: usable[0]?.id ?? '',
    deletingDefaultMessage: null,
  }
}
