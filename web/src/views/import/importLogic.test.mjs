import assert from 'node:assert/strict'
import test from 'node:test'
import {
  areImportPreviewParamsConsistent,
  buildConfigImportRequest,
  buildPreviewFieldRows,
  canAcceptAsyncSourceResult,
  canProceedFromStep1State,
  canProceedFromStep2State,
  canSubmitImportConfirmState,
  classifyImportConfirmError,
  countBlockingIssues,
  createEmptyImportDraft,
  createPreviewCoordinator,
  decodeStrictUtf8Bytes,
  extractStep1ParseIssues,
  fetchAllPaginatedNodes,
  formatIncompleteNodesWarning,
  formatPreviewFieldValue,
  groupImportIssues,
  hasUncommittedImportState,
  invalidateDraftSource,
  MAX_IMPORT_BYTES,
  validateConfigImportCreatedResponse,
  validateImportConfigText,
  validateSelectedEntryEdits,
} from './importLogic.ts'

test('严格 UTF-8 解码与预览提交参数一致性校验', () => {
  const validBuf = new TextEncoder().encode('bindPort = 7000\n# 中文注释').buffer
  const ok = decodeStrictUtf8Bytes(validBuf)
  assert.equal(ok.ok, true)
  if (ok.ok) assert.match(ok.text, /中文注释/)

  // 非法 GBK 字节序列必须报错拒绝，而不是静默生成 U+FFFD 乱码
  const invalidGbk = new Uint8Array([0xd6, 0xd0, 0xce, 0xc4]).buffer
  const bad = decodeStrictUtf8Bytes(invalidGbk)
  assert.equal(bad.ok, false)
  if (!bad.ok) assert.match(bad.error, /UTF-8/)

  // 入口猜错导致首次预览漏传 frps_id / public_host 时应能检出参数不一致
  assert.equal(
    areImportPreviewParamsConsistent(
      { content: 'serverAddr="a"', node_id: 'n1' },
      { content: 'serverAddr="a"', node_id: 'n1', frps_id: 'frps_manual_X' },
      'frpc',
    ),
    false,
  )
  assert.equal(
    areImportPreviewParamsConsistent(
      { content: 'serverAddr="a"', node_id: 'n1', frps_id: 'frps_manual_X' },
      { content: 'serverAddr="a"', node_id: 'n1', frps_id: 'frps_manual_X' },
      'frpc',
    ),
    true,
  )
})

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

test('确认提交响应契约校验：仅 201 且结构完整、desired_state=stopped 才通过', () => {
  const ok = validateConfigImportCreatedResponse(201, {
    instance_id: 'inst_1',
    tunnel_ids: ['t1'],
    visitor_ids: [],
    desired_state: 'stopped',
  })
  assert.equal(ok.instance_id, 'inst_1')

  for (const [status, body] of [
    [200, { instance_id: 'inst_1', tunnel_ids: [], visitor_ids: [], desired_state: 'stopped' }],
    [200, { error: { code: 'bad', message: 'oops' } }],
    [204, undefined],
    [201, null],
    [201, { instance_id: '', tunnel_ids: [], visitor_ids: [], desired_state: 'stopped' }],
    [201, { instance_id: 'inst_1', tunnel_ids: 'bad', visitor_ids: [], desired_state: 'stopped' }],
    [201, { instance_id: 'inst_1', tunnel_ids: [], visitor_ids: [], desired_state: 'running' }],
  ]) {
    assert.throws(
      () => validateConfigImportCreatedResponse(status, body),
      (err) => err && err.code === 'invalid_response',
    )
  }
})

test('确认提交错误分类：明确拒绝 409/413/422 保留输入，任意 5xx / 非 201 2xx / 超时进入待确认', () => {
  const rejected = classifyImportConfirmError({
    status: 409,
    code: 'port_conflict',
    message: '端口冲突',
    issues: [{ severity: 'conflict', code: 'port_conflict', message: '6022 被占用', index: 0 }],
    fields: [],
  })
  assert.equal(rejected.kind, 'rejected')
  assert.equal(rejected.issues.length, 1)

  const rejected413 = classifyImportConfirmError({
    status: 413,
    code: 'payload_too_large',
    message: '请求体过大',
  })
  assert.equal(rejected413.kind, 'rejected')
  assert.match(rejected413.message, /1 MiB/)

  for (const uncertainErr of [
    { status: 0, code: 'request_timeout', message: '超时' },
    { status: 200, code: 'invalid_response', message: '非 201' },
    { status: 500, code: 'internal_error', message: '即使带 JSON 错误码的 500 也必须待确认' },
    { status: 502, code: 'invalid_response', message: 'Bad Gateway' },
    { status: 503, code: 'service_unavailable', message: '带 code 的 503 也必须待确认' },
    { status: 504, code: 'invalid_response', message: 'Gateway Timeout' },
    { status: 408, code: 'timeout', message: 'Request Timeout' },
  ]) {
    assert.equal(classifyImportConfirmError(uncertainErr).kind, 'uncertain')
  }
})

test('源码版本单一失效、文件读取竞态、第 2 步版本门控与自动匹配分离', () => {
  const draft = createEmptyImportDraft('devices')
  draft.rawText = 'serverAddr = "a.test"'
  draft.fileReading = true
  assert.equal(
    canProceedFromStep1State({ textOk: true, fileReading: true, previewLoading: false }),
    false,
  )

  draft.fileReading = false
  draft.previewVersion = draft.sourceVersion
  draft.autoSuggestedFrpsId = 'frps_auto_A'
  draft.itemEdits = { 0: { selected: false, name: 'old-A' } }
  draft.acknowledgedRisk = true

  assert.equal(
    canAcceptAsyncSourceResult({ version: 0, sessionId: 1 }, { version: 0, sessionId: 1 }),
    true,
  )

  // 触发唯一失效入口：版本号递增、旧编辑/勾选/自动 frps 清空，旧异步结果全部作废
  const v2 = invalidateDraftSource(draft)
  assert.equal(v2, 1)
  assert.equal(draft.previewVersion, null)
  assert.deepEqual(draft.itemEdits, {})
  assert.equal(draft.autoSuggestedFrpsId, null)
  assert.equal(draft.acknowledgedRisk, false)
  assert.equal(
    canAcceptAsyncSourceResult({ version: 0, sessionId: 1 }, { version: v2, sessionId: 1 }),
    false,
  )
  assert.equal(
    canAcceptAsyncSourceResult({ version: v2, sessionId: 1 }, { version: v2, sessionId: 2 }),
    false,
  )

  const stalePreview = { kind: 'frpc', tunnels: [], issues: [], can_confirm: true }
  assert.equal(
    canProceedFromStep2State({
      sourceVersion: v2,
      previewVersion: 0,
      fileReading: false,
      step2Valid: true,
      previewData: stalePreview,
      previewPending: false,
      previewLoading: false,
      previewError: null,
    }),
    false,
  )

  // 结果待确认锁定期间，即使版本一致也不允许再次提交
  assert.equal(
    canSubmitImportConfirmState({
      sourceVersion: v2,
      previewVersion: v2,
      fileReading: false,
      confirming: false,
      confirmUncertainLocked: true,
      step2Valid: true,
      previewData: stalePreview,
      previewPending: false,
      previewLoading: false,
      previewError: null,
      hasEntryEditErrors: false,
      blockingIssueCount: 0,
      acknowledgedRisk: true,
    }),
    false,
  )

  // 换新配置后的预览请求不应把 A 的 autoSuggestedFrpsId 当手选带上
  const nextReq = buildConfigImportRequest(draft, null)
  assert.equal(nextReq.frps_id, undefined)
})

test('第 1 步识别语法/解析错误：即使预览带 kind 也不允许跳过第 1 步', () => {
  const issues = extractStep1ParseIssues({
    kind: 'frpc',
    tunnels: [],
    issues: [{ severity: 'error', code: 'invalid_syntax', message: '第 2 行语法错误', line: 2 }],
    can_confirm: false,
  })
  assert.equal(issues.length, 1)
  assert.equal(issues[0].code, 'invalid_syntax')

  const targetIssues = extractStep1ParseIssues({
    kind: 'frpc',
    tunnels: [],
    issues: [{ severity: 'error', code: 'node_required', message: '请选择设备' }],
    can_confirm: false,
  })
  assert.equal(targetIssues.length, 0)
})

test('设备分页按 total 取完，并检测提前空页、短页与页数上限', async () => {
  const full = await fetchAllPaginatedNodes(
    async (page) => ({
      items: page === 1 ? [{ id: '1' }, { id: '2' }] : [{ id: '3' }],
      total: 3,
    }),
    { pageSize: 2, maxPages: 10 },
  )
  assert.equal(full.items.length, 3)
  assert.equal(full.incompleteReason, null)
  assert.equal(formatIncompleteNodesWarning(full), '')

  const shortRes = await fetchAllPaginatedNodes(
    async () => ({ items: [{ id: '1' }], total: 5 }),
    { pageSize: 2, maxPages: 10 },
  )
  assert.equal(shortRes.incompleteReason, 'early_short_page')
  assert.match(formatIncompleteNodesWarning(shortRes), /未加载完整/)

  const emptyRes = await fetchAllPaginatedNodes(
    async (page) => (page === 1 ? { items: [{ id: '1' }, { id: '2' }], total: 5 } : { items: [], total: 5 }),
    { pageSize: 2, maxPages: 10 },
  )
  assert.equal(emptyRes.incompleteReason, 'early_empty_page')

  const limitRes = await fetchAllPaginatedNodes(
    async () => ({ items: [{ id: 'x' }, { id: 'y' }], total: 10 }),
    { pageSize: 2, maxPages: 2 },
  )
  assert.equal(limitRes.incompleteReason, 'page_limit_reached')
  assert.equal(limitRes.loadedCount, 4)
})

test('未提交状态判断与清密重置', () => {
  const empty = createEmptyImportDraft('devices')
  assert.equal(hasUncommittedImportState(empty), false)

  const dirty = { ...empty, rawText: 'auth.token = "secret123"' }
  assert.equal(hasUncommittedImportState(dirty), true)

  const completed = { ...dirty, step: 5 }
  assert.equal(hasUncommittedImportState(completed), false)
})
