export interface CascadeFrpsInput {
  id: string
  name?: string | null
  node_id: string
  instance: { deleting?: boolean }
}

export interface CascadeFrpcInput {
  frps_id: string
  node_id: string
  instance: { deleting?: boolean }
}

/**
 * 与后端 checkDetachClients 规则一致：
 * 若本节点某台尚未标记删除的 frps 至少存在一条 frpc，且所有连接它的 frpc 都位于本节点并正等待删除，
 * 则解除管理时会一并解除该 frps。
 */
export function findCascadeDetachFrps<T extends CascadeFrpsInput>(
  nodeId: string,
  frpsList: readonly T[],
  frpcList: readonly CascadeFrpcInput[],
): T[] {
  return frpsList.filter((s) => {
    if (s.node_id !== nodeId || s.instance.deleting) return false
    const clients = frpcList.filter((c) => c.frps_id === s.id)
    return (
      clients.length > 0 &&
      clients.every((c) => c.node_id === nodeId && Boolean(c.instance.deleting))
    )
  })
}
