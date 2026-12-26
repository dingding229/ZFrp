import assert from 'node:assert/strict'
import test from 'node:test'
import {
  buildConfigImportRequest,
  buildPreviewFieldRows,
  classifyImportConfirmError,
  countBlockingIssues,
  createEmptyImportDraft,
  createPreviewCoordinator,
  formatPreviewFieldValue,
  groupImportIssues,
  hasUncommittedImportState,
  MAX_IMPORT_BYTES,
  validateImportConfigText,
  validateSelectedEntryEdits,
} from './importLogic.ts'

test('配置文本校验：限制 1 MiB、空内容与二进制 NUL 字节', () => {
  assert.equal(validateImportConfigText('').ok, false)
  assert.equal(validateImportConfigText('   \n ').ok, false)
  assert.equal(validateImportConfigText('bindPort = 7000\u0000').ok, false)

  const overText = 'a'.repeat(MAX_IMPORT_BYTES + 1)
  const overRes = validateImportConfigText(overText)
  assert.equal(overRes.ok, false)
  assert.match(overRes.error, /1 MiB/)

  const exactRes = validateImportConfigText('a'.repeat(MAX_IMPORT_BYTES))
  assert.equal(exactRes.ok, true)
  assert.equal(exactRes.bytes, MAX_IMPORT_BYTES)
})

test('快速变更合并防抖与递增序号丢弃旧响应', async () => {
  const executedSeqs = []
  const delivered = []
  const resolvers = new Map()

  const coordinator = createPreviewCoordinator({
    delayMs: 25,
    execute: (params, _signal, seq) => {
      executedSeqs.push({ params, seq })
      return new Promise((resolve, reject) => {
        resolvers.set(seq, { resolve, reject, params })
      })
    },
    onSuccess: (res, seq) => {
      delivered.push({ res, seq })
    },
  })

  // 1) 连续快速触发 3 次，应只发出最后一次（防抖合并）
  const p1 = coordinator.schedule({ node_id: 'n1' })
  const p2 = coordinator.schedule({ node_id: 'n2' })
  const p3 = coordinator.schedule({ node_id: 'n3' })
  await new Promise((r) => setTimeout(r, 45))
  assert.equal(executedSeqs.length, 1)
  assert.deepEqual(executedSeqs[0].params, { node_id: 'n3' })

  const seqA = executedSeqs[0].seq
  // 2) 在第 A 次请求未返回前立即发起第 B 次新请求（immediate）
  const p4 = coordinator.schedule({ node_id: 'n4' }, { immediate: true })
  const seqB = executedSeqs[1].seq
  assert.ok(seqB > seqA)

  // 第 B 次先返回，第 A 次后返回 -> 第 A 次旧响应必须被丢弃，不能覆盖 B
  resolvers.get(seqB).resolve({ chosen: 'n4' })
  await p4
  resolvers.get(seqA).resolve({ chosen: 'n3_stale' })
  await Promise.all([p1, p2, p3])

  assert.deepEqual(delivered, [{ res: { chosen: 'n4' }, seq: seqB }])
})

test('问题按五类分组、保留 line 与 index 定位并展开错误代码说明', () => {
  const grouped = groupImportIssues([
    { severity: 'error', code: 'missing_port', message: '缺少 serverPort', line: 3, field: 'server_port' },
    { severity: 'conflict', code: 'already_connected', message: '与面板现有配置或本次选择冲突，请调整对应字段' },
    { severity: 'conflict', code: 'port_conflict', message: '端口 8080 已被占用', line: 12, index: 0 },
    { severity: 'unsupported', code: 'unsupported_plugin', message: '暂不支持 plugin', line: 18 },
    { severity: 'ignored', code: 'log_ignored', message: 'log.to 将由面板接管', line: 5 },
    { severity: 'warning', code: 'tpl_warn', message: '不执行模板', line: 2 },
  ])

  assert.equal(grouped.must_fix.length, 1)
  assert.equal(grouped.must_fix[0].line, 3)
  assert.equal(grouped.conflict.length, 2)
  assert.match(grouped.conflict[0].message, /不能重复接入同一台 frps/)
  assert.match(grouped.conflict[0].message, /already_connected/)
  assert.equal(grouped.conflict[1].index, 0)
  assert.equal(grouped.unsupported.length, 1)
  assert.equal(grouped.ignored.length, 1)
  assert.equal(grouped.warning.length, 1)
  assert.equal(countBlockingIssues(grouped), 3)
})

test('敏感字段仅显示“已填写”且不回显明文', () => {
  assert.equal(
    formatPreviewFieldValue({ key: 'auth_token', value: 'SuperSecretToken123456' }),
    '已填写',
  )
  assert.equal(formatPreviewFieldValue({ key: 'bind_port', value: 7000 }), '7000')

  const rows = buildPreviewFieldRows(
    { name: 'main-frps', bind_port: 7000, auth_token: 'leak-check' },
    ['secret_key'],
  )
  assert.equal(rows.find((r) => r.key === 'auth_token')?.displayValue, '已填写')
  assert.equal(rows.find((r) => r.key === 'secret_key')?.displayValue, '已填写')
  assert.ok(!JSON.stringify(rows).includes('leak-check'))
})

test('请求构建与空名称/空端口校验：未勾选不发送，TCP/UDP 清空端口转 0 自动分配', () => {
  const preview = {
    kind: 'frpc',
    tunnels: [
      { index: 0, kind: 'proxy', fields: { name: 'ssh', type: 'tcp', remote_port: 6022 }, importable: true },
      { index: 1, kind: 'proxy', fields: { name: 'web', type: 'tcp', remote_port: 8080 }, importable: true },
      { index: 2, kind: 'visitor', fields: { name: 'v1', bind_port: 3389 }, importable: true },
      { index: 3, kind: 'visitor', fields: { name: 'v2', bind_port: 3390 }, importable: false },
    ],
    issues: [],
    can_confirm: true,
  }
  const draft = {
    ...createEmptyImportDraft('devices'),
    rawText: 'serverAddr = "1.2.3.4"',
    kind: 'frpc',
    nodeId: 'node_1',
    frpsId: 'frps_1',
    itemEdits: {
      0: { selected: false },
      1: { selected: true, name: 'web-renamed', port: null },
      2: { selected: true, name: '  ', port: null },
    },
  }

  const editErrors = validateSelectedEntryEdits(draft, preview)
  assert.equal(editErrors[1], undefined)
  assert.ok(editErrors[2]?.nameError, 'empty visitor name must be rejected')
  assert.ok(editErrors[2]?.portError, 'empty visitor bind_port must be rejected')

  const req = buildConfigImportRequest(draft, preview)
  assert.equal(req.kind, 'frpc')
  assert.deepEqual(req.tunnels, [
    { index: 1, name: 'web-renamed', remote_port: 0 },
    { index: 2 },
  ])
})

test('确认提交错误分类：明确拒绝保留 issues/fields，网络或代理异常进入结果待确认', () => {
  const rejected = classifyImportConfirmError({
    status: 409,
    code: 'port_conflict',
    message: '端口冲突',
    issues: [{ severity: 'conflict', code: 'port_conflict', message: '6022 被占用', index: 0 }],
    fields: [],
  })
  assert.equal(rejected.kind, 'rejected')
  assert.equal(rejected.issues.length, 1)

  for (const uncertainErr of [
    { status: 0, code: 'request_timeout', message: '超时' },
    { status: 502, code: 'invalid_response', message: 'Bad Gateway' },
    { status: 504, code: 'invalid_response', message: 'Gateway Timeout' },
  ]) {
    assert.equal(classifyImportConfirmError(uncertainErr).kind, 'uncertain')
  }
})

test('未提交状态判断与清密重置', () => {
  const empty = createEmptyImportDraft('devices')
  assert.equal(hasUncommittedImportState(empty), false)

  const dirty = { ...empty, rawText: 'auth.token = "secret123"' }
  assert.equal(hasUncommittedImportState(dirty), true)

  const completed = { ...dirty, step: 5 }
  assert.equal(hasUncommittedImportState(completed), false)
})
