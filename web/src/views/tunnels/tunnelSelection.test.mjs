import assert from 'node:assert/strict'
import test from 'node:test'
import { resolveInitialFrpcSelection } from './tunnelSelection.ts'

const deletingFrpc = {
  id: 'frpc-deleting',
  name: 'edge-deleting',
  instance: { deleting: true },
}

const usableFrpcA = {
  id: 'frpc-usable-a',
  name: 'edge-a',
  instance: { deleting: false },
}

const usableFrpcB = {
  id: 'frpc-usable-b',
  name: 'edge-b',
  instance: {},
}

test('默认连接正在删除时，frpc_id 留空不自动改选，并返回明确提示', () => {
  const result = resolveInitialFrpcSelection(
    [deletingFrpc, usableFrpcA, usableFrpcB],
    'frpc-deleting',
    'frpc-deleting',
  )
  assert.equal(result.frpcId, '')
  assert.ok(result.deletingDefaultMessage)
  assert.match(result.deletingDefaultMessage, /edge-deleting/)
  assert.match(result.deletingDefaultMessage, /正在删除/)
})

test('默认连接可用时，直接选中该默认连接且无报错提示', () => {
  const result = resolveInitialFrpcSelection(
    [deletingFrpc, usableFrpcA, usableFrpcB],
    'frpc-usable-b',
    'frpc-usable-b',
  )
  assert.equal(result.frpcId, 'frpc-usable-b')
  assert.equal(result.deletingDefaultMessage, null)
})

test('未指定默认连接时，跳过正在删除项并预选第一台可用连接', () => {
  const result = resolveInitialFrpcSelection([deletingFrpc, usableFrpcA, usableFrpcB], '')
  assert.equal(result.frpcId, 'frpc-usable-a')
  assert.equal(result.deletingDefaultMessage, null)
})

test('未指定默认连接且仅存在正在删除的 frpc 时，frpc_id 留空', () => {
  const result = resolveInitialFrpcSelection([deletingFrpc], undefined)
  assert.equal(result.frpcId, '')
  assert.equal(result.deletingDefaultMessage, null)
})

test('用户已手动改选其他可用连接后，后续列表刷新不会覆盖用户选择', () => {
  const result = resolveInitialFrpcSelection(
    [deletingFrpc, usableFrpcA, usableFrpcB],
    'frpc-deleting',
    'frpc-usable-b',
  )
  assert.equal(result.frpcId, 'frpc-usable-b')
  assert.equal(result.deletingDefaultMessage, null)
})
