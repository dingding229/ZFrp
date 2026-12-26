import test from 'node:test'
import assert from 'node:assert/strict'
import { existsSync } from 'node:fs'
import { registerHooks } from 'node:module'
import { fileURLToPath } from 'node:url'

registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier.startsWith('.') && !/\.[cm]?[jt]s$/.test(specifier) && context.parentURL) {
      const candidate = new URL(`${specifier}.ts`, context.parentURL)
      if (existsSync(fileURLToPath(candidate))) {
        return { shortCircuit: true, url: candidate.href }
      }
    }
    return nextResolve(specifier, context)
  },
})

const { BoundedQueryRunner } = await import('./boundedQuery.ts')
const { goToLower } = await import('./logContract.ts')
const {
  SNAPSHOT_MIN_INTERVAL_MS,
  createLogSession,
  createSnapshotThrottleMap,
  dispatchLogSessionEvent,
  isLiveIncomplete,
} = await import('./logSession.ts')
const { addDaysInZoneMs, startOfCalendarDayInZoneMs } = await import('../stats/trafficTime.ts')

// 独立于实现的筛选 Oracle（对齐 Go strings.ToLower 逐码点行为）
const ORACLE_RANK = {
  trace: 0,
  debug: 1,
  info: 2,
  warn: 3,
  warning: 3,
  error: 4,
  err: 4,
  fatal: 5,
}

function oracleGoLower(s) {
  let out = ''
  for (const ch of s) {
    const low = ch.toLowerCase()
    const cp = low.codePointAt(0)
    out += cp !== undefined ? String.fromCodePoint(cp) : low
  }
  return out
}

function oracleMatches(rawLine, levelFilter, keyword) {
  if (levelFilter !== 'all') {
    const rank = ORACLE_RANK[oracleGoLower(String(rawLine.level ?? '').trim())]
    if (rank === undefined || rank < ORACLE_RANK[levelFilter]) return false
  }
  const kw = oracleGoLower(keyword.trim())
  return !kw || oracleGoLower(String(rawLine.text)).includes(kw)
}

/** 32 位十六进制固定宽度 pos，与 api/openapi.yaml ^[0-9a-f]{32}$ 一致 */
function fmtPos(n) {
  return n.toString(16).padStart(32, '0')
}

function mkLine(seq, posNum = seq, level = 'info', text = `line-${seq}`) {
  return {
    id: `id_${seq}`,
    pos: fmtPos(posNum),
    time: new Date(1_700_000_000_000 + seq * 1000).toISOString(),
    level,
    text,
  }
}

function lineIdsOf(state) {
  return state.live.displayItems.filter((i) => i.kind === 'line').map((i) => i.lineId)
}

function hasGapItem(state) {
  return state.live.displayItems.some((i) => i.kind === 'gap')
}

test('阻塞1（反例）：跨通道两个方向的 epoch 交叉与连续两次换 epoch（无退役列表）', () => {
  // 去掉修复（仅由最新快照决定 epoch / epochObserveSeq 守卫 / staging）后：
  // 方向 A 会被迟到 R1 反向替换成旧 ep_opaque_1；方向 B 会被迟到 WS 块反向替换成旧 ep_opaque_1。

  // --- 方向 A：posEpoch=null 时发 R1（设备此时在 A）；设备切到 B 并先推 WS(B)，随后旧 R1 返回 A ---
  let now = 10_000
  const throttleMap = createSnapshotThrottleMap()
  const t0 = createLogSession({
    sessionId: 1,
    instanceId: 'ins_a',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  let s = t0.session
  const r1 = t0.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(r1)

  // WS 先到达不透明新 token 'tok_b'（早于 R1 返回）：暂存并作废 R1，但此时未满 1s 先定时
  now = 10_100
  const wsB = dispatchLogSessionEvent(
    s,
    {
      type: 'realtime_chunk',
      sessionId: 1,
      chunk: {
        posEpoch: 'tok_b',
        lines: [mkLine(201, 1, 'info', 'new-b-line')],
        dropped: 0,
        covered: { start: fmtPos(1), end: fmtPos(2) },
      },
    },
    { nowMs: () => now, throttleMap },
  )
  s = wsB.session
  assert.ok(wsB.effects.some((e) => e.type === 'abort_request' && e.requestId === r1.requestId))
  assert.equal(s.live.posEpoch, null)

  // 即使未触发 abort 导致 R1 迟到返回旧 'tok_a'，因为 issuedEpochObserveSeq 落后，必须忽略
  now = 10_200
  s = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: r1.requestId,
      posEpoch: 'tok_a',
      lines: [mkLine(10, 10, 'info', 'stale-a-line')],
      covered: { start: fmtPos(10), end: fmtPos(11) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  ).session
  assert.equal(s.live.posEpoch, null)
  assert.equal(lineIdsOf(s).includes('id_10'), false)

  // 到 1s 门限后发出 R2 并确认 'tok_b'，暂存的 'tok_b' 块随之正常并入
  now = 11_000
  const tm2 = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 1 }, { nowMs: () => now, throttleMap })
  s = tm2.session
  const r2 = tm2.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(r2)
  s = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: r2.requestId,
      posEpoch: 'tok_b',
      lines: [mkLine(202, 2, 'info', 'snap-b-line')],
      covered: { start: fmtPos(2), end: fmtPos(3) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  ).session
  assert.equal(s.live.posEpoch, 'tok_b')
  assert.deepEqual(lineIdsOf(s), ['id_201', 'id_202'])
  assert.equal(hasGapItem(s), false)

  // --- 方向 B：最新 HTTP 先确认 'tok_b'，延迟的旧 WS 'tok_a' 随后首次抵达 ---
  now += 2_000
  const wsOldA = dispatchLogSessionEvent(
    s,
    {
      type: 'realtime_chunk',
      sessionId: 1,
      chunk: {
        posEpoch: 'tok_a',
        lines: [mkLine(11, 1, 'info', 'late-old-a')],
        dropped: 0,
        covered: { start: fmtPos(1), end: fmtPos(2) },
      },
    },
    { nowMs: () => now, throttleMap },
  )
  s = wsOldA.session
  // 暂存期间不切换当前 epoch，也不混入旧行，发出最新快照 R3 验证
  assert.equal(s.live.posEpoch, 'tok_b')
  assert.equal(lineIdsOf(s).includes('id_11'), false)
  const r3 = wsOldA.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(r3)

  s = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: r3.requestId,
      posEpoch: 'tok_b',
      lines: [mkLine(202, 2, 'info', 'snap-b-line')],
      covered: { start: fmtPos(2), end: fmtPos(3) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  ).session
  assert.equal(s.live.posEpoch, 'tok_b')
  assert.deepEqual(lineIdsOf(s), ['id_201', 'id_202'])

  // --- 连续两次换 epoch（tok_b -> tok_m -> tok_z）：在 R_m 返回前又收到 tok_z ---
  now += 2_000
  const trM = dispatchLogSessionEvent(
    s,
    {
      type: 'realtime_chunk',
      sessionId: 1,
      chunk: {
        posEpoch: 'tok_m',
        lines: [mkLine(301, 1, 'info', 'mid-m')],
        dropped: 0,
        covered: { start: fmtPos(1), end: fmtPos(2) },
      },
    },
    { nowMs: () => now, throttleMap },
  )
  s = trM.session
  const rM = trM.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(rM)

  now += 200
  const trZ = dispatchLogSessionEvent(
    s,
    {
      type: 'realtime_chunk',
      sessionId: 1,
      chunk: {
        posEpoch: 'tok_z',
        lines: [mkLine(401, 1, 'info', 'final-z')],
        dropped: 0,
        covered: { start: fmtPos(1), end: fmtPos(2) },
      },
    },
    { nowMs: () => now, throttleMap },
  )
  s = trZ.session
  assert.ok(trZ.effects.some((e) => e.type === 'abort_request' && e.requestId === rM.requestId))

  now += 1_000
  const tmZ = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 1 }, { nowMs: () => now, throttleMap })
  s = tmZ.session
  const rZ = tmZ.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(rZ)

  s = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: rZ.requestId,
      posEpoch: 'tok_z',
      lines: [mkLine(402, 2, 'info', 'snap-z')],
      covered: { start: fmtPos(2), end: fmtPos(3) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  ).session
  assert.equal(s.live.posEpoch, 'tok_z')
  assert.deepEqual(lineIdsOf(s), ['id_401', 'id_402'])
})

test('阻塞2（反例）：latest(null)->C->D 连续后收敛不重复、带行 null/期间丢行不清除、三页 null 退避、retry_snapshot 先 abort、永久 422 丢弃游标', () => {
  // 去掉修复（tailProven 跨页证明 / startConfirmGen+startTailSeq 核对 / retry_snapshot 先 abort / 游标失败丢弃）后：
  // 1. latest(null)->C(有效)->D(有效) 已连续仍永久每轮重复查询；
  // 2. retry_snapshot 在途时直接丢弃旧请求不发 abort。
  let now = 20_000
  const throttleMap = createSnapshotThrottleMap()

  // --- 子场景 A：latest(null, lines=[]) -> C([2,3), [B], 'D') -> D([1,2), [A], null) 收敛后不再发任何请求 ---
  const tA = createLogSession({
    sessionId: 20,
    instanceId: 'ins_conv',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  let sA = tA.session
  const aP1 = tA.effects.find((e) => e.type === 'fetch_snapshot')
  now += 50
  const aR1 = dispatchLogSessionEvent(
    sA,
    {
      type: 'snapshot_success',
      sessionId: 20,
      requestId: aP1.requestId,
      posEpoch: 'ep_1',
      lines: [],
      covered: null,
      nextCursor: 'C',
    },
    { nowMs: () => now, throttleMap },
  )
  sA = aR1.session
  assert.equal(sA.live.tailDirty, true)
  now += aR1.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const aFC = dispatchLogSessionEvent(sA, { type: 'snapshot_timer_fired', sessionId: 20 }, { nowMs: () => now, throttleMap })
  sA = aFC.session
  const aP2 = aFC.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(aP2.cursor, 'C')

  // 制造较早处已有 row_0 [0,1) 使 C([2,3), next='D') 后仍需往前走到 D([1,2)) 合拢缺口
  now += 20
  sA = dispatchLogSessionEvent(
    sA,
    {
      type: 'realtime_chunk',
      sessionId: 20,
      chunk: { posEpoch: 'ep_1', lines: [mkLine(0, 0)], dropped: 0, covered: { start: fmtPos(0), end: fmtPos(1) } },
    },
    { nowMs: () => now, throttleMap },
  ).session

  now += 30
  const aR2 = dispatchLogSessionEvent(
    sA,
    {
      type: 'snapshot_success',
      sessionId: 20,
      requestId: aP2.requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(2, 2)],
      covered: { start: fmtPos(2), end: fmtPos(3) },
      nextCursor: 'D',
    },
    { nowMs: () => now, throttleMap },
  )
  sA = aR2.session
  // tailProven 成立且 startConfirmGen/startTailSeq 未变 -> tailDirty 已清！仅因 [0,1) 与 [2,3) 缺口继续走到第 3 页 D
  assert.equal(sA.live.tailDirty, false)
  now += aR2.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const aFD = dispatchLogSessionEvent(sA, { type: 'snapshot_timer_fired', sessionId: 20 }, { nowMs: () => now, throttleMap })
  sA = aFD.session
  const aP3 = aFD.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(aP3.cursor, 'D')

  now += 50
  const aR3 = dispatchLogSessionEvent(
    sA,
    {
      type: 'snapshot_success',
      sessionId: 20,
      requestId: aP3.requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(1, 1)],
      covered: { start: fmtPos(1), end: fmtPos(2) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  )
  sA = aR3.session
  // 全部合拢：无断档、无在途、无定时器，后续不会再有任何请求！
  assert.deepEqual(lineIdsOf(sA), ['id_0', 'id_1', 'id_2'])
  assert.equal(hasGapItem(sA), false)
  assert.equal(isLiveIncomplete(sA), false)
  assert.equal(sA.sched.round, null)
  assert.equal(sA.sched.timerArmed, false)
  assert.equal(aR3.effects.length, 0)

  // --- 子场景 B：latest(null) 到 C(有效) 期间收到新丢行 -> startTailSeq 变化，不得清 tailDirty ---
  now += 2_000
  const dropBetween = dispatchLogSessionEvent(
    sA,
    {
      type: 'realtime_chunk',
      sessionId: 20,
      chunk: { posEpoch: 'ep_1', lines: [mkLine(10, 10)], dropped: 1, covered: null },
    },
    { nowMs: () => now, throttleMap },
  )
  sA = dropBetween.session
  const bP1 = dropBetween.effects.find((e) => e.type === 'fetch_snapshot')
  now += 50
  const bR1 = dispatchLogSessionEvent(
    sA,
    {
      type: 'snapshot_success',
      sessionId: 20,
      requestId: bP1.requestId,
      posEpoch: 'ep_1',
      lines: [],
      covered: null,
      nextCursor: 'C2',
    },
    { nowMs: () => now, throttleMap },
  )
  sA = bR1.session
  now += bR1.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const bFC = dispatchLogSessionEvent(sA, { type: 'snapshot_timer_fired', sessionId: 20 }, { nowMs: () => now, throttleMap })
  sA = bFC.session
  const bP2 = bFC.effects.find((e) => e.type === 'fetch_snapshot')
  // 期间发生新的丢行，tailSeq 变更！
  now += 20
  sA = dispatchLogSessionEvent(
    sA,
    {
      type: 'realtime_chunk',
      sessionId: 20,
      chunk: { posEpoch: 'ep_1', lines: [mkLine(12, 12)], dropped: 2, covered: null },
    },
    { nowMs: () => now, throttleMap },
  ).session
  // 即使在途 C2 返回有效 covered，因 startTailSeq !== tailSeq，绝对不能清 tailDirty
  now += 20
  const bR2 = dispatchLogSessionEvent(
    sA,
    {
      type: 'snapshot_success',
      sessionId: 20,
      requestId: bP2.requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(9, 9)],
      covered: { start: fmtPos(9), end: fmtPos(10) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  )
  sA = bR2.session
  assert.equal(sA.live.tailDirty, true)
  assert.equal(hasGapItem(sA), true)

  // --- 子场景 C：三页全部为 covered=null（或中间出现带行的 null 页），第 3 页结束后进入 2s -> 5s 退避、支持 retry_snapshot 先发 abort 与 422 丢弃游标 ---
  const t0 = createLogSession({
    sessionId: 2,
    instanceId: 'ins_b',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  let s = t0.session
  const p1 = t0.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(p1.cursor, undefined)

  // 第 1 页 latest: covered=null, lines=[], nextCursor='C'
  now += 50
  const r1 = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 2,
      requestId: p1.requestId,
      posEpoch: 'ep_1',
      lines: [],
      covered: null,
      nextCursor: 'C',
    },
    { nowMs: () => now, throttleMap },
  )
  s = r1.session
  now += r1.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const fC = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = fC.session
  const p2 = fC.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(p2.cursor, 'C')

  // 第 2 页 C 为 covered=null 且返回了行 [mkLine(10,10)]：破坏空 null 链！即使 D 非空也不清 tailDirty
  now += 50
  const r2 = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 2,
      requestId: p2.requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(10, 10)],
      covered: null,
      nextCursor: 'D',
    },
    { nowMs: () => now, throttleMap },
  )
  s = r2.session
  now += r2.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const fD = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = fD.session
  const p3 = fD.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(p3.cursor, 'D')

  // 在途请求 p3 未回前点「重新补齐」：必须先对 p3 发 abort_request，再开新一轮！
  now += 1_000
  const manualMid = dispatchLogSessionEvent(s, { type: 'retry_snapshot', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = manualMid.session
  assert.ok(manualMid.effects.some((e) => e.type === 'abort_request' && e.requestId === p3.requestId))
  const newRoundReq = manualMid.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(newRoundReq && newRoundReq.cursor === undefined)

  // 让三页全是 covered=null（空页 -> 空页 -> 空页）触发第 1 次 2000ms 退避
  now += 50
  const n1 = dispatchLogSessionEvent(
    s,
    { type: 'snapshot_success', sessionId: 2, requestId: newRoundReq.requestId, posEpoch: 'ep_1', lines: [], covered: null, nextCursor: 'C3' },
    { nowMs: () => now, throttleMap },
  )
  s = n1.session
  now += n1.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const n2f = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = n2f.session
  now += 50
  const n2 = dispatchLogSessionEvent(
    s,
    { type: 'snapshot_success', sessionId: 2, requestId: n2f.effects.find((e) => e.type === 'fetch_snapshot').requestId, posEpoch: 'ep_1', lines: [], covered: null, nextCursor: 'D3' },
    { nowMs: () => now, throttleMap },
  )
  s = n2.session
  now += n2.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const n3f = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = n3f.session
  now += 50
  const n3 = dispatchLogSessionEvent(
    s,
    { type: 'snapshot_success', sessionId: 2, requestId: n3f.effects.find((e) => e.type === 'fetch_snapshot').requestId, posEpoch: 'ep_1', lines: [], covered: null, nextCursor: 'E3' },
    { nowMs: () => now, throttleMap },
  )
  s = n3.session
  assert.equal(hasGapItem(s), true)
  assert.equal(n3.effects.find((e) => e.type === 'schedule_snapshot')?.delayMs, 2000)

  // 验证第 2 轮失败进入 5000ms 退避，以及永久 422 游标丢弃
  now += 2000
  const round2 = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = round2.session
  const r2p1 = round2.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(r2p1.cursor, undefined)
  now += 50
  const f2 = dispatchLogSessionEvent(
    s,
    { type: 'snapshot_failure', sessionId: 2, requestId: r2p1.requestId, message: '网络超时' },
    { nowMs: () => now, throttleMap },
  )
  s = f2.session
  assert.equal(f2.effects.find((e) => e.type === 'schedule_snapshot')?.delayMs, 5000)

  // 触发新实时块重置退避，测试游标 C_dead 返回 422 丢弃游标
  now += 100
  const dropEv = dispatchLogSessionEvent(
    s,
    {
      type: 'realtime_chunk',
      sessionId: 2,
      chunk: { posEpoch: 'ep_1', lines: [mkLine(15, 15)], dropped: 2, covered: null },
    },
    { nowMs: () => now, throttleMap },
  )
  s = dropEv.session
  now += dropEv.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const r4 = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = r4.session
  const r4p1 = r4.effects.find((e) => e.type === 'fetch_snapshot')
  now += 50
  const r4s1 = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 2,
      requestId: r4p1.requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(14, 14), mkLine(15, 15)],
      covered: { start: fmtPos(14), end: fmtPos(16) },
      nextCursor: 'C_dead',
    },
    { nowMs: () => now, throttleMap },
  )
  s = r4s1.session
  now += 1000
  const r4c = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, { nowMs: () => now, throttleMap })
  s = r4c.session
  const reqCdead = r4c.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(reqCdead.cursor, 'C_dead')

  now += 50
  const fail422 = dispatchLogSessionEvent(
    s,
    { type: 'snapshot_failure', sessionId: 2, requestId: reqCdead.requestId, message: '游标无效 (422)' },
    { nowMs: () => now, throttleMap },
  )
  s = fail422.session
  assert.equal(s.sched.round, null)
  now += 1000
  const manualRetry = dispatchLogSessionEvent(s, { type: 'retry_snapshot', sessionId: 2 }, { nowMs: () => now, throttleMap })
  const retryReq = manualRetry.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(retryReq)
  assert.equal(retryReq.cursor, undefined)
})

test('阻塞3（反例）：独立历史保存每页 covered，页间不相接或含 null 页提示缺口，游标失效保留已加载并可重开', () => {
  // 去掉修复（historyList 记录页级 covered 与断档标记、cursorInvalid 处理）后：
  // 历史页不相接不会显示“此处可能缺少日志”，422 不会出现重新打开入口。
  const t0 = createLogSession({
    sessionId: 3,
    instanceId: 'ins_h',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 50,
    alreadySubscribed: true,
  })
  const h1 = dispatchLogSessionEvent(t0.session, { type: 'enter_history', sessionId: 3 })
  let s = dispatchLogSessionEvent(h1.session, {
    type: 'history_page_success',
    sessionId: 3,
    requestId: h1.effects[0].requestId,
    posEpoch: 'ep_1',
    lines: [mkLine(20, 20), mkLine(21, 21)],
    covered: { start: fmtPos(20), end: fmtPos(22) },
    nextCursor: 'cur_mid',
  }).session

  // 中间来了一页扫描预算空页（covered=null）且指向更早文件
  const h2 = dispatchLogSessionEvent(s, { type: 'load_earlier_history', sessionId: 3 })
  s = dispatchLogSessionEvent(h2.session, {
    type: 'history_page_success',
    sessionId: 3,
    requestId: h2.effects[0].requestId,
    posEpoch: 'ep_1',
    lines: [],
    covered: null,
    nextCursor: 'cur_old',
  }).session

  // 更早页有效覆盖 [5, 7)，与 [20, 22) 不相接且中间有 null 页 -> 必须插「此处可能缺少日志」
  const h3 = dispatchLogSessionEvent(s, { type: 'load_earlier_history', sessionId: 3 })
  s = dispatchLogSessionEvent(h3.session, {
    type: 'history_page_success',
    sessionId: 3,
    requestId: h3.effects[0].requestId,
    posEpoch: 'ep_1',
    lines: [mkLine(5, 5), mkLine(6, 6)],
    covered: { start: fmtPos(5), end: fmtPos(7) },
    nextCursor: 'cur_invalid',
  }).session

  assert.deepEqual(
    s.history.displayItems.map((it) => (it.kind === 'gap' ? `GAP:${it.text}` : it.lineId)),
    ['id_5', 'id_6', 'GAP:此处可能缺少日志', 'id_20', 'id_21'],
  )

  // 设备离线再上线仍保留已加载历史与游标；遇到 409 node_offline（cursorInvalid=false）不得误清游标
  const hOfflineReq = dispatchLogSessionEvent(s, { type: 'load_earlier_history', sessionId: 3 })
  assert.equal(hOfflineReq.effects[0].type, 'fetch_history_page')
  s = dispatchLogSessionEvent(hOfflineReq.session, { type: 'node_status_changed', sessionId: 3, online: false }).session
  s = dispatchLogSessionEvent(s, {
    type: 'history_page_failure',
    sessionId: 3,
    requestId: hOfflineReq.effects[0].requestId,
    message: '节点离线',
    isNodeOffline: true,
    cursorInvalid: false,
  }).session
  assert.equal(s.viewMode, 'history')
  assert.equal(s.history.nextCursor, 'cur_invalid')
  assert.equal(s.history.cursorInvalidNotice, false)
  assert.equal(s.history.errorOffline, true)
  s = dispatchLogSessionEvent(s, { type: 'node_status_changed', sessionId: 3, online: true }).session

  // 游标失效（422）保留已加载内容，清空游标并设置 cursorInvalidNotice
  const h4 = dispatchLogSessionEvent(s, { type: 'load_earlier_history', sessionId: 3 })
  s = dispatchLogSessionEvent(h4.session, {
    type: 'history_page_failure',
    sessionId: 3,
    requestId: h4.effects[0].requestId,
    message: '游标失效',
    cursorInvalid: true,
  }).session
  assert.equal(s.history.cursorInvalidNotice, true)
  assert.equal(s.history.nextCursor, null)
  assert.equal(s.history.lineCount, 4)

  // 重新打开历史：清空旧历史并重新拉取最新历史页
  const reopen = dispatchLogSessionEvent(s, { type: 'enter_history', sessionId: 3 })
  assert.equal(reopen.session.history.cursorInvalidNotice, false)
  assert.equal(reopen.effects.find((e) => e.type === 'fetch_history_page')?.cursor, undefined)

  // 历史裁剪边界：covered.end 必须严格大于最后保留行的 pos（右端不含），不得等于最后保留行的 pos
  const hTrimOpen = dispatchLogSessionEvent(reopen.session, {
    type: 'history_page_success',
    sessionId: 3,
    requestId: reopen.effects.find((e) => e.type === 'fetch_history_page').requestId,
    posEpoch: 'ep_1',
    lines: [mkLine(1, 1), mkLine(2, 2), mkLine(3, 3), mkLine(4, 4), mkLine(5, 5)],
    covered: { start: fmtPos(1), end: fmtPos(6) },
    nextCursor: null,
  }).session
  const trimmed = dispatchLogSessionEvent(hTrimOpen, {
    type: 'set_max_lines',
    sessionId: 3,
    maxLines: 3,
  }).session
  assert.equal(trimmed.history.trimmedNewest, true)
  assert.equal(trimmed.history.lineCount, 3)
  assert.equal(trimmed.history.pages[0].covered.end, fmtPos(4))
  assert.ok(trimmed.history.pages[0].covered.end > fmtPos(3))
})

test('暂存区溢出（反例）：换代溢出持久提示 windowReplacedNotice；同代溢出在区间间形成缺口并由回填补齐', () => {
  // 去掉修复（switched && stagedOverflowed 设置 windowReplacedNotice）后：
  // 33 块各 10 行超过 32 块上限但低于 maxLines=1000，后续快照不覆盖被丢块时顶部提示会静默消失。
  let now = 40_000
  const throttleMap = createSnapshotThrottleMap()

  // --- 场景 A：换代 + 33 块每块 10 行 + maxLines=1000，后续快照仅返回 L131..L330 ---
  const t0 = createLogSession({
    sessionId: 31,
    instanceId: 'ins_ovf1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 1000,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  let s1 = t0.session
  for (let b = 0; b < 33; b += 1) {
    now += 20
    const startPos = b * 10 + 1
    const endPos = startPos + 10
    const lines = Array.from({ length: 10 }, (_, k) => mkLine(startPos + k, startPos + k))
    const tr = dispatchLogSessionEvent(
      s1,
      {
        type: 'realtime_chunk',
        sessionId: 31,
        chunk: { posEpoch: 'ep_new', lines, dropped: 0, covered: { start: fmtPos(startPos), end: fmtPos(endPos) } },
      },
      { nowMs: () => now, throttleMap },
    )
    s1 = tr.session
  }
  assert.equal(s1.live.stagedOverflow, true)

  now += 1_000
  const tm1 = dispatchLogSessionEvent(s1, { type: 'snapshot_timer_fired', sessionId: 31 }, { nowMs: () => now, throttleMap })
  s1 = tm1.session
  const req1 = tm1.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(req1)

  const snapLines = Array.from({ length: 200 }, (_, i) => mkLine(131 + i, 131 + i))
  now += 50
  const res1 = dispatchLogSessionEvent(
    s1,
    {
      type: 'snapshot_success',
      sessionId: 31,
      requestId: req1.requestId,
      posEpoch: 'ep_new',
      lines: snapLines,
      covered: { start: fmtPos(131), end: fmtPos(331) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  )
  s1 = res1.session
  assert.equal(s1.live.windowReplacedNotice, true)
  assert.equal(lineIdsOf(s1).length, 320)

  // 后续第二次同代次最新快照同样只返回 L131..L330：绝不能清掉顶部 windowReplacedNotice！
  now += res1.effects.find((e) => e.type === 'schedule_snapshot').delayMs
  const tm2 = dispatchLogSessionEvent(s1, { type: 'snapshot_timer_fired', sessionId: 31 }, { nowMs: () => now, throttleMap })
  s1 = tm2.session
  const req2 = tm2.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(req2)
  now += 50
  s1 = dispatchLogSessionEvent(
    s1,
    {
      type: 'snapshot_success',
      sessionId: 31,
      requestId: req2.requestId,
      posEpoch: 'ep_new',
      lines: snapLines,
      covered: { start: fmtPos(131), end: fmtPos(331) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  ).session
  assert.equal(s1.live.tailDirty, false)
  assert.equal(s1.live.windowReplacedNotice, true)
  assert.equal(hasGapItem(s1), false)

  // --- 场景 B：未切换 epoch 时暂存溢出（先有 L1..L10，触发暂存后涌入 33 块同代次），被丢块在区间间形成缺口并由回填补齐 ---
  const tSame = createLogSession({
    sessionId: 32,
    instanceId: 'ins_ovf2',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 1000,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  let s2 = dispatchLogSessionEvent(tSame.session, {
    type: 'snapshot_success',
    sessionId: 32,
    requestId: tSame.effects[0].requestId,
    posEpoch: 'ep_same',
    lines: Array.from({ length: 10 }, (_, k) => mkLine(k + 1, k + 1)),
    covered: { start: fmtPos(1), end: fmtPos(11) },
    nextCursor: null,
  }, { nowMs: () => now, throttleMap }).session

  // 迟到异代块开启暂存，随后 33 个连续同代块到达，导致首个同代暂存块 L11..L20 被挤出暂存区
  now += 1_500
  s2 = dispatchLogSessionEvent(
    s2,
    {
      type: 'realtime_chunk',
      sessionId: 32,
      chunk: { posEpoch: 'ep_old_late', lines: [mkLine(999, 1)], dropped: 0, covered: { start: fmtPos(1), end: fmtPos(2) } },
    },
    { nowMs: () => now, throttleMap },
  ).session
  for (let b = 0; b < 33; b += 1) {
    now += 10
    const startPos = 11 + b * 10
    const lines = Array.from({ length: 10 }, (_, k) => mkLine(startPos + k, startPos + k))
    s2 = dispatchLogSessionEvent(
      s2,
      {
        type: 'realtime_chunk',
        sessionId: 32,
        chunk: { posEpoch: 'ep_same', lines, dropped: 0, covered: { start: fmtPos(startPos), end: fmtPos(startPos + 10) } },
      },
      { nowMs: () => now, throttleMap },
    ).session
  }
  now += 1_000
  const tmS2 = dispatchLogSessionEvent(s2, { type: 'snapshot_timer_fired', sessionId: 32 }, { nowMs: () => now, throttleMap })
  s2 = tmS2.session
  const rS2 = tmS2.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(rS2)
  now += 30
  const resS2 = dispatchLogSessionEvent(
    s2,
    {
      type: 'snapshot_success',
      sessionId: 32,
      requestId: rS2.requestId,
      posEpoch: 'ep_same',
      lines: Array.from({ length: 200 }, (_, i) => mkLine(141 + i, 141 + i)),
      covered: { start: fmtPos(141), end: fmtPos(341) },
      nextCursor: 'C_gap_11_20',
    },
    { nowMs: () => now, throttleMap },
  )
  s2 = resS2.session
  // 只要暂存区发生溢出（无论是否换代或有无左锚点），一律设置持久 windowReplacedNotice；同时 [1,11) 与 [21,341) 之间出现缺口并触发补齐
  assert.equal(s2.live.windowReplacedNotice, true)
  assert.equal(isLiveIncomplete(s2), true)
  assert.equal(hasGapItem(s2), true)
  assert.ok(resS2.effects.some((e) => e.type === 'schedule_snapshot' || e.type === 'fetch_snapshot'))
  assert.equal('roundId' in (s2.sched.round ?? {}), false)
  assert.equal('cursorChain' in (s2.sched.round ?? {}), false)
  assert.equal('nextRoundSeq' in s2.sched, false)

  // --- 场景 C：清屏后同 epoch 暂存溢出（无左锚点），分别验证「无后续游标」与「有后续游标 C/D 仅覆盖 L90..L130」两种情形 ---
  for (const hasNextCursor of [false, true]) {
    now += 3_000
    const sid = hasNextCursor ? 34 : 33
    const tClr = createLogSession({
      sessionId: sid,
      instanceId: `ins_clr_${sid}`,
      nodeOnline: true,
      levelFilter: 'all',
      keyword: '',
      maxLines: 1000,
      alreadySubscribed: true,
      nowMs: () => now,
      throttleMap,
    })
    let sc = dispatchLogSessionEvent(
      tClr.session,
      {
        type: 'snapshot_success',
        sessionId: sid,
        requestId: tClr.effects[0].requestId,
        posEpoch: 'ep_same',
        lines: [mkLine(1, 1)],
        covered: { start: fmtPos(1), end: fmtPos(2) },
        nextCursor: null,
      },
      { nowMs: () => now, throttleMap },
    ).session
    sc = dispatchLogSessionEvent(sc, { type: 'clear_display', sessionId: sid }, { nowMs: () => now, throttleMap }).session
    assert.equal(sc.live.windowReplacedNotice, false)

    // 落后旧 epoch 块开启暂存，随后 33 个同 epoch 块挤掉 L1..L10
    now += 1_500
    sc = dispatchLogSessionEvent(
      sc,
      {
        type: 'realtime_chunk',
        sessionId: sid,
        chunk: { posEpoch: 'ep_old', lines: [mkLine(900, 1)], dropped: 0, covered: { start: fmtPos(1), end: fmtPos(2) } },
      },
      { nowMs: () => now, throttleMap },
    ).session
    for (let b = 0; b < 33; b += 1) {
      now += 10
      const startPos = b * 10 + 1
      const lines = Array.from({ length: 10 }, (_, k) => mkLine(startPos + k, startPos + k))
      sc = dispatchLogSessionEvent(
        sc,
        {
          type: 'realtime_chunk',
          sessionId: sid,
          chunk: { posEpoch: 'ep_same', lines, dropped: 0, covered: { start: fmtPos(startPos), end: fmtPos(startPos + 10) } },
        },
        { nowMs: () => now, throttleMap },
      ).session
    }
    now += 1_000
    const tmC1 = dispatchLogSessionEvent(sc, { type: 'snapshot_timer_fired', sessionId: sid }, { nowMs: () => now, throttleMap })
    sc = tmC1.session
    const reqC1 = tmC1.effects.find((e) => e.type === 'fetch_snapshot')
    assert.ok(reqC1)
    now += 50
    const resC1 = dispatchLogSessionEvent(
      sc,
      {
        type: 'snapshot_success',
        sessionId: sid,
        requestId: reqC1.requestId,
        posEpoch: 'ep_same',
        lines: Array.from({ length: 200 }, (_, i) => mkLine(131 + i, 131 + i)),
        covered: { start: fmtPos(131), end: fmtPos(331) },
        nextCursor: hasNextCursor ? 'C_only_90' : null,
      },
      { nowMs: () => now, throttleMap },
    )
    sc = resC1.session
    assert.equal(sc.live.windowReplacedNotice, true)

    // 驱动后续翻页 / 补齐轮次直至收敛：cursor='C_only_90' 仅覆盖 L90..L130，最新页仍返回 L131..L330
    let pendingEffects = resC1.effects
    for (let step = 0; step < 6; step += 1) {
      let req = pendingEffects.find((e) => e.type === 'fetch_snapshot')
      if (!req) {
        const tmEff = pendingEffects.find((e) => e.type === 'schedule_snapshot')
        if (!tmEff) break
        now += tmEff.delayMs
        const tmRes = dispatchLogSessionEvent(
          sc,
          { type: 'snapshot_timer_fired', sessionId: sid },
          { nowMs: () => now, throttleMap },
        )
        sc = tmRes.session
        req = tmRes.effects.find((e) => e.type === 'fetch_snapshot')
      }
      if (!req) break
      now += 50
      const isCursorPage = req.cursor === 'C_only_90'
      const nextRes = dispatchLogSessionEvent(
        sc,
        {
          type: 'snapshot_success',
          sessionId: sid,
          requestId: req.requestId,
          posEpoch: 'ep_same',
          lines: isCursorPage
            ? Array.from({ length: 41 }, (_, i) => mkLine(90 + i, 90 + i))
            : Array.from({ length: 200 }, (_, i) => mkLine(131 + i, 131 + i)),
          covered: isCursorPage ? { start: fmtPos(90), end: fmtPos(131) } : { start: fmtPos(131), end: fmtPos(331) },
          nextCursor: isCursorPage ? null : hasNextCursor ? 'C_only_90' : null,
        },
        { nowMs: () => now, throttleMap },
      )
      sc = nextRes.session
      pendingEffects = nextRes.effects
    }
    assert.equal(sc.live.tailDirty, false)
    assert.equal(sc.live.windowReplacedNotice, true)
    assert.equal(hasGapItem(sc), false)
  }
})

test('阻塞4（反例）：Go strings.ToLower 实时筛选与接口结果不二次过滤（含 ΟΣ/σ、İ、中文、ASCII）', () => {
  // 去掉修复（goToLower 与信任接口结果）后：JS 原生 toLowerCase 将 ΟΣ 变成 ος（不含 σ），İ 变成 i\u0307（不等于 i）。
  assert.equal(goToLower('ΟΣ'), 'οσ')
  assert.equal(goToLower('ΟΣ').includes(goToLower('σ')), true)
  assert.equal(goToLower('İ'), 'i')
  assert.equal(goToLower('中文ASCII_Warn'), '中文ascii_warn')

  // 1. 关键词 σ：HTTP 返回 'ΟΣ' 不被丢弃；WS 推送 'ΟΣ' 与 '无关' 时正确保留 'ΟΣ'
  const tSigma = createLogSession({
    sessionId: 4,
    instanceId: 'ins_u1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: 'σ',
    maxLines: 100,
    alreadySubscribed: true,
  })
  let s = dispatchLogSessionEvent(tSigma.session, {
    type: 'snapshot_success',
    sessionId: 4,
    requestId: tSigma.effects[0].requestId,
    posEpoch: 'ep_1',
    lines: [mkLine(1, 1, 'info', '后端返回 ΟΣ 匹配')],
    covered: { start: fmtPos(1), end: fmtPos(2) },
    nextCursor: null,
  }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 4,
    chunk: {
      posEpoch: 'ep_1',
      lines: [
        mkLine(2, 2, 'info', '实时推来 ΟΣ 文本'),
        mkLine(3, 3, 'info', '不应保留的 ASCII 行'),
      ],
      dropped: 0,
      covered: { start: fmtPos(2), end: fmtPos(4) },
    },
  }).session
  assert.deepEqual(lineIdsOf(s), ['id_1', 'id_2'])

  // 2. 关键词 İ / i、中文、ASCII 验证
  const tDotI = createLogSession({
    sessionId: 5,
    instanceId: 'ins_u2',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: 'i',
    maxLines: 100,
    alreadySubscribed: true,
  })
  let s2 = dispatchLogSessionEvent(tDotI.session, {
    type: 'snapshot_success',
    sessionId: 5,
    requestId: tDotI.effects[0].requestId,
    posEpoch: 'ep_1',
    lines: [],
    covered: { start: fmtPos(1), end: fmtPos(1) },
    nextCursor: null,
  }).session
  s2 = dispatchLogSessionEvent(s2, {
    type: 'realtime_chunk',
    sessionId: 5,
    chunk: {
      posEpoch: 'ep_1',
      lines: [
        mkLine(10, 1, 'info', 'İ 中文Log ASCII'),
        mkLine(11, 2, 'info', '中文无命中'),
      ],
      dropped: 0,
      covered: { start: fmtPos(1), end: fmtPos(3) },
    },
  }).session
  assert.deepEqual(lineIdsOf(s2), ['id_10'])
})

test('阻塞5（反例）：1.5 秒慢响应配合持续通知不自取消，结束后只补查一次，超时保留旧数据', async () => {
  // 去掉修复（BoundedQueryRunner 待刷新标记）后：持续自动通知会不断中止 1.5s 在途请求导致永远拿不到数据。
  let fetchCount = 0
  let delivered = []
  let errors = []
  let loadingStates = []
  let currentData = ['initial']

  const runner = new BoundedQueryRunner({
    timeoutMs: 2_500,
    fetcher: (signal) =>
      new Promise((resolve, reject) => {
        fetchCount += 1
        const seq = fetchCount
        const t = setTimeout(() => resolve([`batch_${seq}`]), 150)
        signal.addEventListener('abort', () => {
          clearTimeout(t)
          reject(new DOMException('Aborted', 'AbortError'))
        })
      }),
    onLoadingChange: (v) => loadingStates.push(v),
    onSuccess: (data) => {
      currentData = data
      delivered.push(data)
    },
    onError: (err) => {
      if (err) errors.push(err.message)
    },
  })

  runner.triggerManual()
  // 慢响应未结束前连续收到多次自动通知：不能中止在途请求
  for (let i = 0; i < 4; i += 1) {
    await new Promise((r) => setTimeout(r, 25))
    runner.triggerAuto()
  }
  await new Promise((r) => setTimeout(r, 400))
  assert.equal(fetchCount, 2)
  assert.deepEqual(delivered, [['batch_1'], ['batch_2']])
  assert.equal(loadingStates[loadingStates.length - 1], false)

  // 超时后保留已有旧数据并给出错误；若期间收到自动通知，按退避延迟补查一次，不立即循环
  let timeoutFails = 0
  const timeoutRunner = new BoundedQueryRunner({
    timeoutMs: 60,
    failureRetryDelayMs: 90,
    fetcher: (signal) =>
      new Promise((resolve, reject) => {
        timeoutFails += 1
        if (timeoutFails >= 2) {
          setTimeout(() => resolve(['recovered_after_retry']), 10)
          return
        }
        signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')))
      }),
    onLoadingChange: (v) => loadingStates.push(v),
    onSuccess: (data) => {
      currentData = data
    },
    onError: (err) => {
      if (err) errors.push(err.message)
    },
  })
  timeoutRunner.triggerManual()
  await new Promise((r) => setTimeout(r, 20))
  // 在途超时过程中到来一次自动通知：记录待刷新标记
  timeoutRunner.triggerAuto()
  // 第 80ms 刚超时完：已回调错误并保留旧数据，且因有退避间隔还未立即重查第 2 次
  await new Promise((r) => setTimeout(r, 60))
  assert.deepEqual(currentData, ['batch_2'])
  assert.ok(errors.some((m) => m.includes('请求超时')))
  assert.equal(timeoutFails, 1)
  // 经过 failureRetryDelayMs 后按正常间隔补一次成功且停止循环
  await new Promise((r) => setTimeout(r, 150))
  assert.equal(timeoutFails, 2)
  assert.deepEqual(currentData, ['recovered_after_retry'])
  assert.equal(loadingStates[loadingStates.length - 1], false)
  runner.dispose()
  timeoutRunner.dispose()
})

test('阻塞6（反例）：裁剪后记录 minKeptPos 下限，迟到旧覆盖按其截断且不触发窗外补齐', () => {
  // 去掉修复（minKeptPos 下限截断）后：cap=1 保留 B(pos=5) 后，迟到空页 [4,5) 会扩展左边界并在窗口外产生断档与补齐。
  let now = 30_000
  const throttleMap = createSnapshotThrottleMap()
  const t0 = createLogSession({
    sessionId: 6,
    instanceId: 'ins_cap',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 1,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  let s = dispatchLogSessionEvent(
    t0.session,
    {
      type: 'snapshot_success',
      sessionId: 6,
      requestId: t0.effects[0].requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(4, 4), mkLine(5, 5)],
      covered: { start: fmtPos(4), end: fmtPos(6) },
      nextCursor: 'C_old',
    },
    { nowMs: () => now, throttleMap },
  ).session

  assert.deepEqual(lineIdsOf(s), ['id_5'])
  assert.equal(s.live.minKeptPos, fmtPos(5))
  assert.equal(s.live.truncatedAtTop, true)
  assert.equal(hasGapItem(s), false)

  // 人为注入更早覆盖 [2, 4) 与 [4, 5) 的迟到消息：必须被 minKeptPos=5 截断/忽略，绝不引发窗外断档
  now += 2_000
  const late = dispatchLogSessionEvent(
    s,
    {
      type: 'realtime_chunk',
      sessionId: 6,
      chunk: {
        posEpoch: 'ep_1',
        lines: [],
        dropped: 0,
        covered: { start: fmtPos(2), end: fmtPos(4) },
      },
    },
    { nowMs: () => now, throttleMap },
  )
  s = late.session
  assert.deepEqual(s.live.coveredIntervals, [{ start: fmtPos(5), end: fmtPos(6) }])
  assert.equal(hasGapItem(s), false)
  assert.equal(isLiveIncomplete(s), false)
  assert.equal(late.effects.some((e) => e.type === 'fetch_snapshot'), false)
})

test('基础回归：HTTP [L2..L201] 早于 WS [L1]、两次丢行、全局 1 秒硬节流与 logs.ended', () => {
  // HTTP 先于 WS L1 到达
  const t0 = createLogSession({
    sessionId: 7,
    instanceId: 'ins_base',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 500,
    alreadySubscribed: true,
  })
  let s = dispatchLogSessionEvent(t0.session, {
    type: 'snapshot_success',
    sessionId: 7,
    requestId: t0.effects[0].requestId,
    posEpoch: 'ep_1',
    lines: Array.from({ length: 200 }, (_, i) => mkLine(i + 2, i + 2)),
    covered: { start: fmtPos(2), end: fmtPos(202) },
    nextCursor: 'cur_2',
  }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 7,
    chunk: {
      posEpoch: 'ep_1',
      lines: [mkLine(1, 1)],
      dropped: 0,
      covered: { start: fmtPos(1), end: fmtPos(2) },
    },
  }).session
  assert.equal(lineIdsOf(s)[0], 'id_1')
  assert.equal(hasGapItem(s), false)

  // 两次连续丢行均标记断档提示
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 7,
    chunk: { posEpoch: 'ep_1', lines: [mkLine(205, 205)], dropped: 3, covered: null },
  }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 7,
    chunk: { posEpoch: 'ep_1', lines: [mkLine(210, 210)], dropped: 4, covered: null },
  }).session
  assert.deepEqual(
    s.live.displayItems.slice(-4).map((x) => (x.kind === 'gap' ? 'GAP' : x.lineId)),
    ['id_205', 'GAP', 'id_210', 'GAP'],
  )

  // 1 秒硬节流与 logs.ended
  let now = 50_000
  const throttleMap = createSnapshotThrottleMap()
  const rt = { nowMs: () => now, throttleMap }
  const sentTimes = []
  const record = (effects) => {
    for (const ef of effects) {
      if (ef.type === 'fetch_snapshot') sentTimes.push(now)
    }
  }
  const st0 = createLogSession({
    sessionId: 8,
    instanceId: 'ins_thr',
    nodeOnline: true,
    levelFilter: 'warn',
    keyword: 'timeout',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  record(st0.effects)
  let st = st0.session
  now = 50_400
  const st1 = dispatchLogSessionEvent(st, { type: 'subscribed', sessionId: 8 }, rt)
  st = st1.session
  record(st1.effects)
  assert.equal(sentTimes.length, 1)

  now = 51_000
  const st2 = dispatchLogSessionEvent(st, { type: 'snapshot_timer_fired', sessionId: 8 }, rt)
  st = st2.session
  record(st2.effects)
  assert.equal(sentTimes.length, 2)
  assert.ok(sentTimes[1] - sentTimes[0] >= SNAPSHOT_MIN_INTERVAL_MS)

  st = dispatchLogSessionEvent(st, { type: 'subscribe_error', sessionId: 8, message: 'logs_ended' }, rt).session
  assert.equal(st.subState, 'sub_error')
  assert.equal(hasGapItem(st), true)
})

test('模拟设备（pos + covered + pos_epoch）三步交错压测：校验全窗严格升序、无静默缺行与 1s 底线', () => {
  const LEVELS = ['trace', 'debug', 'info', 'Warning', 'ERR', 'fatal', '']
  const PAGE_LIMIT = 30
  const MAX_LINES = 80

  class PosDevice {
    constructor(rand, levelFilter, keyword) {
      this.rand = rand
      this.levelFilter = levelFilter
      this.keyword = keyword
      this.epochNo = 1
      this.posEpoch = 'ep_1'
      this.nextPosNum = 1
      this.nextIdSeq = 1
      this.fileLines = []
      this.wsConnected = false
      this.subPos = null
      this.wsQueue = []
      this.append(25)
    }

    append(n) {
      for (let i = 0; i < n; i += 1) {
        const posNum = this.nextPosNum
        this.nextPosNum += 1
        const seq = this.nextIdSeq
        this.nextIdSeq += 1
        const rawLevel = LEVELS[seq % LEVELS.length]
        const prev = this.fileLines[this.fileLines.length - 1]
        const level = rawLevel || (prev ? prev.level : '')
        this.fileLines.push({
          id: `dev_${seq}`,
          pos: fmtPos(posNum),
          time: new Date(1_700_000_000_000 + seq * 50).toISOString(),
          level,
          text: `Msg_${seq}_${seq % 4 === 0 ? 'ΟΣ' : 'Norm'}`,
        })
      }
    }

    rotateDropHead() {
      if (this.fileLines.length > 40) this.fileLines.splice(0, 10)
    }

    switchEpochRebuild() {
      this.epochNo += 1
      this.posEpoch = `ep_${this.epochNo}`
      this.nextPosNum = 1
      const rebuilt = []
      for (const old of this.fileLines) {
        const posNum = this.nextPosNum
        this.nextPosNum += 1
        rebuilt.push({ ...old, pos: fmtPos(posNum) })
      }
      this.fileLines = rebuilt
      if (this.wsConnected) this.subPos = fmtPos(this.nextPosNum)
    }

    subscribeFromTail() {
      this.wsConnected = true
      this.wsQueue = []
      this.subPos = fmtPos(this.nextPosNum)
    }

    disconnect() {
      this.wsConnected = false
      this.subPos = null
      this.wsQueue = []
    }

    pushChunk() {
      if (!this.wsConnected || !this.subPos) return
      const pending = this.fileLines.filter((l) => l.pos >= this.subPos)
      if (pending.length === 0) return
      let dropped = 0
      let startIdx = 0
      if (this.rand() < 0.25 && pending.length > 1) {
        dropped = 1 + Math.floor(this.rand() * Math.max(1, pending.length - 1))
        startIdx = Math.min(pending.length - 1, dropped)
      }
      const take = Math.min(pending.length - startIdx, 1 + Math.floor(this.rand() * 5))
      const slice = pending.slice(startIdx, startIdx + take)
      const endNum = Number.parseInt(slice[slice.length - 1].pos, 16) + 1
      this.subPos = fmtPos(endNum)
      const covered = dropped > 0 ? null : { start: slice[0].pos, end: fmtPos(endNum) }
      this.wsQueue.push({ posEpoch: this.posEpoch, lines: slice, dropped, covered })
    }

    flushTailChunk() {
      if (!this.wsConnected || !this.subPos) return
      const pending = this.fileLines.filter((l) => l.pos >= this.subPos)
      if (pending.length === 0) return
      const endNum = Number.parseInt(pending[pending.length - 1].pos, 16) + 1
      this.subPos = fmtPos(endNum)
      this.wsQueue.push({
        posEpoch: this.posEpoch,
        lines: pending,
        dropped: 0,
        covered: { start: pending[0].pos, end: fmtPos(endNum) },
      })
    }

    samplePage(cursor) {
      const epoch = this.posEpoch
      const endPos = fmtPos(this.nextPosNum)
      if (this.fileLines.length === 0) {
        return { posEpoch: epoch, lines: [], covered: null, nextCursor: null }
      }
      let windowEndIdx = this.fileLines.length
      if (cursor) {
        const idx = this.fileLines.findIndex((l) => l.pos >= cursor)
        windowEndIdx = idx >= 0 ? idx : this.fileLines.length
      }
      if (windowEndIdx === 0) {
        return { posEpoch: epoch, lines: [], covered: null, nextCursor: null }
      }
      if (this.rand() < 0.12 && windowEndIdx > 2) {
        const curPos = this.fileLines[windowEndIdx - 1].pos
        return { posEpoch: epoch, lines: [], covered: null, nextCursor: curPos }
      }
      const startIdx = Math.max(0, windowEndIdx - PAGE_LIMIT)
      const rawSlice = this.fileLines.slice(startIdx, windowEndIdx)
      const matched = rawSlice.filter((l) => oracleMatches(l, this.levelFilter, this.keyword))
      const startPos = rawSlice[0].pos
      const sliceEndPos = cursor ? (this.fileLines[windowEndIdx]?.pos ?? endPos) : endPos
      return {
        posEpoch: epoch,
        lines: matched,
        covered: { start: startPos, end: sliceEndPos },
        nextCursor: startIdx > 0 ? startPos : null,
      }
    }
  }

  function makePrng(seed) {
    let x = seed >>> 0
    return () => {
      x = (x * 1664525 + 1013904223) >>> 0
      return x / 4294967296
    }
  }

  for (const seed of [11, 42, 99, 777]) {
    const rand = makePrng(seed)
    const levelFilter = seed === 42 ? 'warn' : 'all'
    const keyword = seed === 99 ? 'σ' : ''
    let now = 100_000
    const throttleMap = createSnapshotThrottleMap()
    const dev = new PosDevice(rand, levelFilter, keyword)

    let session = createLogSession({
      sessionId: seed,
      instanceId: 'ins_pos',
      nodeOnline: true,
      levelFilter,
      keyword,
      maxLines: MAX_LINES,
      connected: false,
      nowMs: () => now,
      throttleMap,
    }).session

    let activeTimerAt = null
    const sentRequests = []
    const sampledResponses = []
    const sentTimestamps = []

    function handleEffects(effects) {
      for (const ef of effects) {
        if (ef.type === 'cancel_snapshot_timer') activeTimerAt = null
        else if (ef.type === 'schedule_snapshot') activeTimerAt = now + ef.delayMs
        else if (ef.type === 'abort_request') {
          for (const q of [sentRequests, sampledResponses]) {
            const idx = q.findIndex((x) => x.requestId === ef.requestId)
            if (idx >= 0) q[idx].aborted = true
          }
        } else if (ef.type === 'fetch_snapshot') {
          sentTimestamps.push(now)
          sentRequests.push({ requestId: ef.requestId, cursor: ef.cursor, aborted: false })
        }
      }
    }

    function assertInvariants(s) {
      const ids = lineIdsOf(s)
      assert.equal(new Set(ids).size, ids.length, '存在重复行')
      if (s.live.paused) return

      // 校验全列表展示行 pos 严格递增（不仅单 run 内）
      const displayedLines = s.live.displayItems.filter((it) => it.kind === 'line')
      for (let i = 1; i < displayedLines.length; i += 1) {
        assert.ok(
          displayedLines[i].pos > displayedLines[i - 1].pos,
          `全列表 pos 未严格递增: ${displayedLines[i - 1].pos} -> ${displayedLines[i].pos}`,
        )
      }

      if (s.live.posEpoch !== dev.posEpoch || s.live.stagedChunks.length > 0) return

      // 当窗口位于当前最新 epoch 时，同一覆盖区间内不得静默遗漏任何匹配行
      const curPosMap = new Map(dev.fileLines.map((l) => [l.id, l]))
      let curRun = []
      const runs = []
      for (const item of s.live.displayItems) {
        if (item.kind === 'gap') {
          if (curRun.length > 0) {
            runs.push(curRun)
            curRun = []
          }
        } else {
          curRun.push(item)
        }
      }
      if (curRun.length > 0) runs.push(curRun)

      for (const run of runs) {
        for (let i = 1; i < run.length; i += 1) {
          const a = curPosMap.get(run[i - 1].lineId)
          const b = curPosMap.get(run[i].lineId)
          if (a && b && a.pos === run[i - 1].pos && b.pos === run[i].pos) {
            for (const f of dev.fileLines) {
              if (f.pos > a.pos && f.pos < b.pos) {
                assert.equal(
                  oracleMatches(f, levelFilter, keyword),
                  false,
                  `无提示区间 (${a.pos}..${b.pos}) 缺失匹配行 ${f.id}`,
                )
              }
            }
          }
        }
      }
    }

    for (let step = 0; step < 180; step += 1) {
      now += 150 + Math.floor(rand() * 450)
      if (rand() < 0.45) dev.append(1 + Math.floor(rand() * 5))
      if (rand() < 0.08) dev.rotateDropHead()
      if (rand() < 0.04) dev.switchEpochRebuild()
      if (rand() < 0.4) dev.pushChunk()

      const roll = rand()
      let tr = null
      if (!dev.wsConnected || roll < 0.1) {
        dev.subscribeFromTail()
        tr = dispatchLogSessionEvent(session, { type: 'subscribed', sessionId: seed }, { nowMs: () => now, throttleMap })
      } else if (roll < 0.16) {
        dev.disconnect()
        tr = dispatchLogSessionEvent(session, { type: 'disconnected', sessionId: seed }, { nowMs: () => now, throttleMap })
      } else if (roll < 0.21) {
        tr = dispatchLogSessionEvent(session, { type: 'resync', sessionId: seed }, { nowMs: () => now, throttleMap })
      } else if (roll < 0.45 && dev.wsQueue.length > 0) {
        const ch = dev.wsQueue.shift()
        tr = dispatchLogSessionEvent(session, { type: 'realtime_chunk', sessionId: seed, chunk: ch }, { nowMs: () => now, throttleMap })
      } else if (roll < 0.62 && sentRequests.length > 0) {
        const req = sentRequests.shift()
        const sampled = dev.samplePage(req.cursor)
        sampledResponses.push({ requestId: req.requestId, aborted: req.aborted, ...sampled })
      } else if (roll < 0.8 && sampledResponses.length > 0) {
        const idx = Math.floor(rand() * sampledResponses.length)
        const resp = sampledResponses.splice(idx, 1)[0]
        if (!resp.aborted && rand() < 0.15) {
          tr = dispatchLogSessionEvent(
            session,
            { type: 'snapshot_failure', sessionId: seed, requestId: resp.requestId, message: '随机失败' },
            { nowMs: () => now, throttleMap },
          )
        } else {
          tr = dispatchLogSessionEvent(
            session,
            {
              type: 'snapshot_success',
              sessionId: seed,
              requestId: resp.requestId,
              posEpoch: resp.posEpoch,
              lines: resp.lines,
              covered: resp.covered,
              nextCursor: resp.nextCursor,
            },
            { nowMs: () => now, throttleMap },
          )
        }
      } else if (activeTimerAt !== null && now >= activeTimerAt) {
        activeTimerAt = null
        tr = dispatchLogSessionEvent(session, { type: 'snapshot_timer_fired', sessionId: seed }, { nowMs: () => now, throttleMap })
      } else if (roll < 0.9) {
        tr = dispatchLogSessionEvent(session, { type: 'pause', sessionId: seed }, { nowMs: () => now, throttleMap })
      } else {
        tr = dispatchLogSessionEvent(session, { type: 'resume', sessionId: seed }, { nowMs: () => now, throttleMap })
      }

      if (tr) {
        session = tr.session
        handleEffects(tr.effects)
      }
      assertInvariants(session)
    }

    if (!dev.wsConnected) {
      dev.subscribeFromTail()
      const trCon = dispatchLogSessionEvent(session, { type: 'subscribed', sessionId: seed }, { nowMs: () => now, throttleMap })
      session = trCon.session
      handleEffects(trCon.effects)
    } else {
      dev.flushTailChunk()
    }
    const trRes = dispatchLogSessionEvent(session, { type: 'resume', sessionId: seed }, { nowMs: () => now, throttleMap })
    session = trRes.session
    handleEffects(trRes.effects)

    for (let settle = 0; settle < 50; settle += 1) {
      while (dev.wsQueue.length > 0) {
        const ch = dev.wsQueue.shift()
        const trWs = dispatchLogSessionEvent(session, { type: 'realtime_chunk', sessionId: seed, chunk: ch }, { nowMs: () => now, throttleMap })
        session = trWs.session
        handleEffects(trWs.effects)
      }
      if (sentRequests.length > 0) {
        const req = sentRequests.shift()
        const sampled = dev.samplePage(req.cursor)
        sampledResponses.push({ requestId: req.requestId, aborted: req.aborted, ...sampled })
        continue
      }
      if (sampledResponses.length > 0) {
        const resp = sampledResponses.shift()
        const trHttp = dispatchLogSessionEvent(
          session,
          {
            type: 'snapshot_success',
            sessionId: seed,
            requestId: resp.requestId,
            posEpoch: resp.posEpoch,
            lines: resp.lines,
            covered: resp.covered,
            nextCursor: resp.nextCursor,
          },
          { nowMs: () => now, throttleMap },
        )
        session = trHttp.session
        handleEffects(trHttp.effects)
        continue
      }
      if (activeTimerAt !== null) {
        now = Math.max(now, activeTimerAt)
        activeTimerAt = null
        const trTm = dispatchLogSessionEvent(session, { type: 'snapshot_timer_fired', sessionId: seed }, { nowMs: () => now, throttleMap })
        session = trTm.session
        handleEffects(trTm.effects)
        continue
      }
      break
    }

    assertInvariants(session)
    assert.equal(hasGapItem(session), false, `seed=${seed} 收敛后不得残留断档提示`)
    assert.equal(session.live.posEpoch, dev.posEpoch, `seed=${seed} 最终必须对齐设备最新 epoch`)
    const allMatched = dev.fileLines
      .filter((l) => oracleMatches(l, levelFilter, keyword))
      .map((l) => l.id)
    const minTailFromLatestRawPage = dev.fileLines
      .slice(-PAGE_LIMIT)
      .filter((l) => oracleMatches(l, levelFilter, keyword))
      .map((l) => l.id)
    const actualIds = lineIdsOf(session)
    assert.ok(actualIds.length >= minTailFromLatestRawPage.length)
    assert.deepEqual(actualIds, allMatched.slice(-actualIds.length))
    for (let i = 1; i < sentTimestamps.length; i += 1) {
      assert.ok(sentTimestamps[i] - sentTimestamps[i - 1] >= SNAPSHOT_MIN_INTERVAL_MS)
    }
  }
})

test('trafficTime 夏令时边界：午夜前跳、构造午夜回拨命中较晚午夜后修正与非午夜跳变', () => {
  const cairoSpring = startOfCalendarDayInZoneMs(2026, 4, 24, 'Africa/Cairo')
  assert.equal(new Date(cairoSpring).toISOString(), '2026-04-23T22:00:00.000Z')
  assert.equal(
    new Date(addDaysInZoneMs(cairoSpring, 1, 'Africa/Cairo')).toISOString(),
    '2026-04-24T21:00:00.000Z',
  )

  const pivotMs = Date.UTC(2026, 9, 29, 22, 0, 0)
  const fakeFallBackParts = (ms) => {
    const offsetMin = ms < pivotMs ? -120 : -180
    const d = new Date(ms - offsetMin * 60_000)
    return {
      year: d.getUTCFullYear(),
      month: d.getUTCMonth() + 1,
      day: d.getUTCDate(),
      hour: d.getUTCHours(),
      minute: d.getUTCMinutes(),
      second: d.getUTCSeconds(),
    }
  }
  assert.equal(
    startOfCalendarDayInZoneMs(2026, 10, 30, 'UTC', fakeFallBackParts),
    Date.UTC(2026, 9, 29, 22, 0, 0),
  )

  const havanaFallBack = startOfCalendarDayInZoneMs(2026, 11, 1, 'America/Havana')
  assert.equal(new Date(havanaFallBack).toISOString(), '2026-11-01T04:00:00.000Z')
  const nySpring = startOfCalendarDayInZoneMs(2026, 3, 8, 'America/New_York')
  assert.equal(new Date(nySpring).toISOString(), '2026-03-08T05:00:00.000Z')
})
