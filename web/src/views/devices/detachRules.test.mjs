import assert from 'node:assert/strict'
import test from 'node:test'
import { findCascadeDetachFrps } from './detachRules.ts'

test('没有 frpc 连接该 frps 时，不列入一并解除管理', () => {
  const frpsList = [
    { id: 'frps-1', name: 'lonely-frps', node_id: 'node-1', instance: { deleting: false } },
  ]
  const res = findCascadeDetachFrps('node-1', frpsList, [])
  assert.deepEqual(res, [])
})

test('存在其他节点的 frpc（即使正在删除）时，不列入一并解除管理', () => {
  const frpsList = [
    { id: 'frps-1', name: 'shared-frps', node_id: 'node-1', instance: { deleting: false } },
  ]
  const frpcList = [
    { frps_id: 'frps-1', node_id: 'node-1', instance: { deleting: true } },
    { frps_id: 'frps-1', node_id: 'node-2', instance: { deleting: false } },
    { frps_id: 'frps-1', node_id: 'node-3', instance: { deleting: true } },
  ]
  const res = findCascadeDetachFrps('node-1', frpsList, frpcList)
  assert.deepEqual(res, [])
})

test('本节点部分 frpc 未标记删除时，不列入一并解除管理', () => {
  const frpsList = [
    { id: 'frps-1', name: 'partial-frps', node_id: 'node-1', instance: { deleting: false } },
  ]
  const frpcList = [
    { frps_id: 'frps-1', node_id: 'node-1', instance: { deleting: true } },
    { frps_id: 'frps-1', node_id: 'node-1', instance: { deleting: false } },
  ]
  const res = findCascadeDetachFrps('node-1', frpsList, frpcList)
  assert.deepEqual(res, [])
})

test('本节点至少有一个 frpc 且全部正在删除时，尚未删除的 frps 列入一并解除管理', () => {
  const frpsList = [
    { id: 'frps-cascade', name: 'cascade-frps', node_id: 'node-1', instance: { deleting: false } },
    { id: 'frps-already-del', name: 'deleting-frps', node_id: 'node-1', instance: { deleting: true } },
    { id: 'frps-other-node', name: 'remote-frps', node_id: 'node-2', instance: { deleting: false } },
  ]
  const frpcList = [
    { frps_id: 'frps-cascade', node_id: 'node-1', instance: { deleting: true } },
    { frps_id: 'frps-cascade', node_id: 'node-1', instance: { deleting: true } },
    { frps_id: 'frps-already-del', node_id: 'node-1', instance: { deleting: true } },
    { frps_id: 'frps-other-node', node_id: 'node-2', instance: { deleting: true } },
  ]
  const res = findCascadeDetachFrps('node-1', frpsList, frpcList)
  assert.deepEqual(
    res.map((s) => s.id),
    ['frps-cascade'],
  )
})
