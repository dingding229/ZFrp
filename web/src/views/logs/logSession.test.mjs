import test from 'node:test'
import assert from 'node:assert/strict'
import {
  buildDisplayItems,
  createLogSession,
  dispatchLogSessionEvent,
  matchesLogFilter,
} from './logSession.ts'
import { addDaysInZoneMs, startOfCalendarDayInZoneMs } from '../stats/trafficTime.ts'

function mkLine(seq, level = 'info', text = `line-${seq}`) {
  return {
    id: `opaque_${seq}`,
    time: new Date(1_700_000_000_000 + seq * 1000).toISOString(),
    level,
    text,
  }
}

function makeRange(fromSeq, toSeqInclusive, level = 'info') {
  const out = []
  for (let i = fromSeq; i <= toSeqInclusive; i += 1) {
    out.push(mkLine(i, level))
  }
  return out
}

function displayIds(state) {
  return state.displayItems.map((item) => (item.kind === 'line' ? item.lineId : `GAP:${item.text}`))
}

test('N1: 改筛选、刷新与连续取消会创建新会话并完全隔离旧请求与旧缓冲', () => {
  const init = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
  })
  let s1 = init.session
  assert.equal(s1.subState, 'waiting_confirm')

  let t = dispatchLogSessionEvent(s1, { type: 'subscribed', sessionId: 1 })
  s1 = t.session
  const req1 = t.effects.find((e) => e.type === 'fetch_history')
  assert.ok(req1 && req1.kind === 'initial')

  t = dispatchLogSessionEvent(s1, {
    type: 'history_success',
    sessionId: 1,
    requestId: req1.requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info', 'old info'), mkLine(2, 'error', 'old error')],
    nextCursor: 'cur_old',
  })
  s1 = t.session

  // N1.1 & N1.3：在“更早日志”在途且暂停期间收到旧筛选行，随后改筛选到 error 并新建会话 2
  t = dispatchLogSessionEvent(s1, { type: 'pause', sessionId: 1 })
  s1 = t.session
  t = dispatchLogSessionEvent(s1, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [mkLine(3, 'info', 'stale paused info')], dropped: 0 },
  })
  s1 = t.session
  t = dispatchLogSessionEvent(s1, { type: 'load_earlier', sessionId: 1 })
  s1 = t.session
  const earlierReq1 = t.effects.find((e) => e.type === 'fetch_history' && e.kind === 'earlier')
  assert.ok(earlierReq1)

  // 新筛选创建会话 2（当前已 subscribed，直接加载新筛选）
  const s2Init = createLogSession({
    sessionId: 2,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'error',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let s2 = s2Init.session
  assert.equal(s2.displayItems.length, 0)
  assert.equal(s2.paused, false)
  const req2 = s2Init.effects.find((e) => e.type === 'fetch_history' && e.kind === 'initial')
  assert.ok(req2)

  // N1.2：连续再改一次筛选到 warn（模拟会话 2 的请求被中止，返回 failure 不得影响会话 3）
  const s3Init = createLogSession({
    sessionId: 3,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'warn',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let s3 = s3Init.session
  const req3 = s3Init.effects.find((e) => e.type === 'fetch_history' && e.kind === 'initial')
  assert.ok(req3)

  // 旧会话 1 的更早日志迟到、旧会话 2 的超时失败迟到，均应被会话 3 直接忽略
  t = dispatchLogSessionEvent(s3, {
    type: 'history_success',
    sessionId: 1,
    requestId: earlierReq1.requestId,
    kind: 'earlier',
    lines: [mkLine(0, 'info', 'stale earlier')],
    nextCursor: 'stale_cursor',
  })
  assert.equal(t.session.displayItems.length, 0)
  assert.equal(t.session.nextCursor, null)

  t = dispatchLogSessionEvent(t.session, {
    type: 'history_failure',
    sessionId: 2,
    requestId: req2.requestId,
    kind: 'initial',
    message: '请求超时，请检查面板连接后重试',
  })
  assert.equal(t.session.logsError, null)

  // 会话 3 返回真实结果
  t = dispatchLogSessionEvent(t.session, {
    type: 'history_success',
    sessionId: 3,
    requestId: req3.requestId,
    kind: 'initial',
    lines: [mkLine(10, 'warn', 'new warn')],
    nextCursor: null,
  })
  s3 = t.session
  assert.deepEqual(displayIds(s3), ['opaque_10'])

  // N1.4：未处于 subscribed（timed_out/waiting_confirm）时改筛选，不得保留旧列表，重新等待确认并走新筛选 initial
  const s4Init = createLogSession({
    sessionId: 4,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'error',
    keyword: 'needle',
    maxLines: 3000,
    alreadySubscribed: false,
  })
  assert.equal(s4Init.session.subState, 'waiting_confirm')
  assert.equal(s4Init.session.displayItems.length, 0)
  assert.equal(s4Init.session.hasLoadedInitial, false)
})

test('N2: 高吞吐限速且历史与缓冲无共同 id 时，按 缓冲 -> 缺口提示 -> 历史 排列且不乱序', () => {
  const init = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let s = init.session
  const reqInit = init.effects.find((e) => e.type === 'fetch_history')

  // 初始仅到达 1..20
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: reqInit.requestId,
    kind: 'initial',
    lines: makeRange(1, 20),
    nextCursor: null,
  }).session

  // 高吞吐限速：dropped=80 并推来 101..105，触发补齐
  const dropRes = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: makeRange(101, 105), dropped: 80 },
  })
  s = dropRes.session
  const reqGap = dropRes.effects.find((e) => e.type === 'fetch_history' && e.kind === 'gap_fill')
  assert.ok(reqGap)

  // 补齐期间继续有 301..303（并再丢 195 行），此时同时只应有 1 个在途补齐请求
  const dropRes2 = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: makeRange(301, 303), dropped: 195 },
  })
  s = dropRes2.session
  assert.equal(
    dropRes2.effects.filter((e) => e.type === 'fetch_history').length,
    0,
    '同一会话同时只允许 1 个在途补齐请求',
  )

  // 第一次补齐返回最新的 400..405（与 1..20、101..105、301..303 均无重叠）
  const gapSuccess = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: reqGap.requestId,
    kind: 'gap_fill',
    lines: makeRange(400, 405),
    nextCursor: null,
  })
  s = gapSuccess.session

  // 验证顺序为 [1..20] -> GAP -> [101..105] -> GAP -> [301..303] -> GAP -> [400..405]
  const lineSegs = s.segments.map((seg) => seg.lines.map((l) => Number(l.lineId.replace('opaque_', ''))))
  assert.deepEqual(lineSegs, [
    Array.from({ length: 20 }, (_, i) => i + 1),
    [101, 102, 103, 104, 105],
    [301, 302, 303],
    [400, 401, 402, 403, 404, 405],
  ])
  const gapItems = s.displayItems.filter((item) => item.kind === 'gap')
  assert.equal(gapItems.length, 3)
})

test('N3 & 暂停期间丢行与恢复补齐：补齐未覆盖旧段时保留缺口，完整衔接时消除缺口', () => {
  const init = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let s = init.session
  const reqInit = init.effects.find((e) => e.type === 'fetch_history')
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: reqInit.requestId,
    kind: 'initial',
    lines: makeRange(1, 5),
    nextCursor: null,
  }).session

  // 暂停期间收到 A=[6..10]，随后断线再重连收到 B=[50..260]（>200 行）
  s = dispatchLogSessionEvent(s, { type: 'pause', sessionId: 1 }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: makeRange(6, 10), dropped: 0 },
  }).session
  // 暂停时冻结 displayItems（仍只显示 1..5），但真实结构 segments 已收到 6..10
  assert.equal(s.displayItems.length, 5)
  assert.equal(s.segments[0].lines.length, 10)

  s = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId: 1 }).session
  s = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 1 }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: makeRange(50, 260), dropped: 0 },
  }).session

  // 点击继续：先立刻出现 1..10 -> 缺口 -> 50..260，并发起唯一补齐
  const resumed = dispatchLogSessionEvent(s, { type: 'resume', sessionId: 1 })
  s = resumed.session
  assert.equal(s.paused, false)
  assert.equal(s.segments.length, 2)
  assert.ok(s.displayItems.some((i) => i.kind === 'gap' && i.text.includes('此处有日志未显示')))
  const gapReq = resumed.effects.find((e) => e.type === 'fetch_history' && e.kind === 'gap_fill')
  assert.ok(gapReq)

  // 最新 200 行只落在 61..260（未覆盖 10..50），A 与 B 之间缺口必须继续保留！
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: gapReq.requestId,
    kind: 'gap_fill',
    lines: makeRange(61, 260),
    nextCursor: null,
  }).session
  assert.equal(s.segments.length, 2)
  assert.ok(s.displayItems.some((i) => i.kind === 'gap'))

  // 对比：若补齐完整覆盖了缺口（8..55），两段合并且缺口自动消除
  const resyncRes = dispatchLogSessionEvent(s, { type: 'resync', sessionId: 1 })
  s = resyncRes.session
  const gapReq2 = resyncRes.effects.find((e) => e.type === 'fetch_history')
  assert.ok(gapReq2)
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: gapReq2.requestId,
    kind: 'gap_fill',
    lines: makeRange(8, 55),
    nextCursor: null,
  }).session
  assert.equal(s.segments.length, 1)
  assert.equal(s.segments[0].lines.length, 260)
  assert.equal(s.displayItems.some((i) => i.kind === 'gap'), false)
})

test('N4: 补齐在途切换实例时旧补齐不污染新会话，新会话可独立订阅与补齐', () => {
  const sAInit = createLogSession({
    sessionId: 10,
    instanceId: 'ins_A',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let sA = sAInit.session
  const reqAInit = sAInit.effects[0]
  sA = dispatchLogSessionEvent(sA, {
    type: 'history_success',
    sessionId: 10,
    requestId: reqAInit.requestId,
    kind: 'initial',
    lines: makeRange(1, 5),
    nextCursor: null,
  }).session
  const reqAGap = dispatchLogSessionEvent(sA, {
    type: 'realtime_chunk',
    sessionId: 10,
    chunk: { lines: [mkLine(9)], dropped: 3 },
  }).effects.find((e) => e.type === 'fetch_history')
  assert.ok(reqAGap)

  // 切换到实例 B
  const sBInit = createLogSession({
    sessionId: 11,
    instanceId: 'ins_B',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: false,
  })
  let sB = sBInit.session
  assert.equal(sB.inFlightHistory, null)
  const subB = dispatchLogSessionEvent(sB, { type: 'subscribed', sessionId: 11 })
  sB = subB.session
  const reqBInit = subB.effects.find((e) => e.type === 'fetch_history')
  sB = dispatchLogSessionEvent(sB, {
    type: 'history_success',
    sessionId: 11,
    requestId: reqBInit.requestId,
    kind: 'initial',
    lines: [mkLine(500, 'info', 'B-line-500')],
    nextCursor: null,
  }).session

  // A 迟到的补齐返回到达当前会话 B，直接忽略；B 自己的实时行与补齐完全不受阻塞
  sB = dispatchLogSessionEvent(sB, {
    type: 'history_success',
    sessionId: 10,
    requestId: reqAGap.requestId,
    kind: 'gap_fill',
    lines: makeRange(1, 9),
    nextCursor: null,
  }).session
  assert.deepEqual(displayIds(sB), ['opaque_500'])

  sB = dispatchLogSessionEvent(sB, {
    type: 'realtime_chunk',
    sessionId: 11,
    chunk: { lines: [mkLine(501, 'info', 'B-line-501')], dropped: 0 },
  }).session
  assert.deepEqual(displayIds(sB), ['opaque_500', 'opaque_501'])
})

test('确认迟到超时恢复、断线重连实时行先到、补齐失败提示、上限淘汰与无级别行过滤', () => {
  // 1. 确认迟到（先超时，再收到 subscribed 自动拉历史）
  let s = createLogSession({
    sessionId: 20,
    instanceId: 'ins_slow',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 5,
  }).session
  s = dispatchLogSessionEvent(s, { type: 'confirm_timeout', sessionId: 20 }).session
  assert.equal(s.subState, 'timed_out')

  const lateSub = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 20 })
  s = lateSub.session
  assert.equal(s.subState, 'subscribed')
  const reqInit = lateSub.effects.find((e) => e.type === 'fetch_history' && e.kind === 'initial')
  assert.ok(reqInit)

  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 20,
    requestId: reqInit.requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info'), mkLine(2, '', 'unleveled'), mkLine(3, 'warn')],
    nextCursor: 'cur_top',
  }).session
  assert.deepEqual(displayIds(s), ['opaque_1', 'opaque_2', 'opaque_3'])

  // 2. 断线重连后新实时行 L5 先到，再由补齐 [3,4,5] 合并消除缺口
  s = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId: 20 }).session
  const reconSub = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 20 })
  s = reconSub.session
  const reqFill = reconSub.effects.find((e) => e.type === 'fetch_history' && e.kind === 'gap_fill')
  assert.ok(reqFill)

  // L5 先于补齐响应到达
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 20,
    chunk: { lines: [mkLine(5, 'info')], dropped: 0 },
  }).session
  assert.ok(s.displayItems.some((i) => i.kind === 'gap'))

  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 20,
    requestId: reqFill.requestId,
    kind: 'gap_fill',
    lines: [mkLine(3, 'warn'), mkLine(4, 'info'), mkLine(5, 'info')],
    nextCursor: null,
  }).session
  assert.deepEqual(displayIds(s), ['opaque_1', 'opaque_2', 'opaque_3', 'opaque_4', 'opaque_5'])

  // 3. 触发限速丢行但补齐失败 -> 断点处必须显示补齐失败标记
  const dropRes = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 20,
    chunk: { lines: [], dropped: 4 },
  })
  s = dropRes.session
  const failReq = dropRes.effects.find((e) => e.type === 'fetch_history')
  s = dispatchLogSessionEvent(s, {
    type: 'history_failure',
    sessionId: 20,
    requestId: failReq.requestId,
    kind: 'gap_fill',
    message: '节点超时',
  }).session
  assert.ok(
    s.displayItems.some((i) => i.kind === 'gap' && i.text.includes('补齐失败：节点超时')),
    '补齐失败应显式标记',
  )

  // 4. 达到 maxLines=5 上限（含暂停态）：丢弃最旧段，留下顶部缺口标记并置空 nextCursor
  s = dispatchLogSessionEvent(s, { type: 'pause', sessionId: 20 }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 20,
    chunk: { lines: makeRange(10, 15), dropped: 0 },
  }).session
  assert.equal(s.truncatedAtTop, true)
  assert.equal(s.nextCursor, null)
  s = dispatchLogSessionEvent(s, { type: 'resume', sessionId: 20 }).session
  const finalLines = s.displayItems.filter((i) => i.kind === 'line')
  assert.equal(finalLines.length, 5)
  assert.equal(s.displayItems[0].kind, 'gap')
  assert.ok(s.displayItems[0].text.includes('达到保留上限'))

  // 5. 无级别行过滤规则：仅 all 时匹配
  assert.equal(matchesLogFilter('', 'stack frame', 'all', ''), true)
  assert.equal(matchesLogFilter('', 'stack frame', 'trace', ''), false)
  assert.equal(matchesLogFilter('', 'stack frame', 'info', ''), false)
})

test('随机事件顺序压测：同一段内与设备真实顺序严格一致、无重复、缺行必有标记', () => {
  const levels = ['trace', 'debug', 'info', 'warn', 'error', '']
  const totalDeviceLines = 240
  const deviceLines = Array.from({ length: totalDeviceLines }, (_, idx) => ({
    id: `dev_${idx}`,
    time: new Date(1_700_000_000_000 + idx * 100).toISOString(),
    level: levels[idx % levels.length],
    text: `payload_${idx}_${idx % 7 === 0 ? 'hit' : 'ok'}`,
  }))
  const seqById = new Map(deviceLines.map((l, idx) => [l.id, idx]))

  function makePrng(seed) {
    let x = seed >>> 0
    return () => {
      x = (x * 1664525 + 1013904223) >>> 0
      return x / 4294967296
    }
  }

  for (const seed of [11, 42, 99, 2026]) {
    const rand = makePrng(seed)
    const levelFilter = seed === 42 ? 'info' : 'all'
    const keyword = seed === 99 ? 'hit' : ''

    let cursorPos = 40 // 设备初始已有前 40 行，之后逐步推进到 240
    let subOffset = cursorPos
    let subConfirmed = false
    const pendingHttp = []

    const init = createLogSession({
      sessionId: seed,
      instanceId: 'ins_rand',
      nodeOnline: true,
      levelFilter,
      keyword,
      maxLines: 90,
    })
    let s = init.session

    function enqueueEffects(effects) {
      for (const ef of effects) {
        if (ef.type === 'fetch_history') {
          let sliceStart
          let sliceEnd
          if (ef.kind === 'earlier') {
            const cur = Number(ef.cursor)
            sliceStart = Math.max(0, cur - 25)
            sliceEnd = cur
          } else {
            // 读取发出或到达时的最新窗口（最多 45 行）
            sliceEnd = Math.min(totalDeviceLines, cursorPos + Math.floor(rand() * 8))
            cursorPos = Math.max(cursorPos, sliceEnd)
            sliceStart = Math.max(0, sliceEnd - 45)
          }
          pendingHttp.push({
            sessionId: ef.sessionId,
            requestId: ef.requestId,
            kind: ef.kind,
            lines: deviceLines.slice(sliceStart, sliceEnd),
            nextCursor: sliceStart > 0 ? String(sliceStart) : null,
          })
        }
      }
    }
    enqueueEffects(init.effects)

    for (let step = 0; step < 160; step += 1) {
      cursorPos = Math.min(totalDeviceLines, cursorPos + Math.floor(rand() * 5))
      const roll = rand()
      let res = null

      if (!subConfirmed || roll < 0.14) {
        subConfirmed = true
        res = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: seed })
      } else if (roll < 0.22) {
        subConfirmed = false
        subOffset = Math.min(cursorPos, subOffset + Math.floor(rand() * 12))
        res = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId: seed })
      } else if (roll < 0.28) {
        res = dispatchLogSessionEvent(s, { type: 'resync', sessionId: seed })
      } else if (roll < 0.56 && subOffset < cursorPos) {
        const dropCount = rand() < 0.3 ? 1 + Math.floor(rand() * 6) : 0
        subOffset = Math.min(cursorPos, subOffset + dropCount)
        const take = Math.min(cursorPos - subOffset, 1 + Math.floor(rand() * 8))
        const chunkLines = deviceLines.slice(subOffset, subOffset + take)
        subOffset += take
        res = dispatchLogSessionEvent(s, {
          type: 'realtime_chunk',
          sessionId: seed,
          chunk: { lines: chunkLines, dropped: dropCount },
        })
      } else if (roll < 0.78 && pendingHttp.length > 0) {
        const idx = Math.floor(rand() * pendingHttp.length)
        const job = pendingHttp.splice(idx, 1)[0]
        if (rand() < 0.2) {
          res = dispatchLogSessionEvent(s, {
            type: 'history_failure',
            sessionId: job.sessionId,
            requestId: job.requestId,
            kind: job.kind,
            message: '随机模拟错误',
          })
        } else {
          res = dispatchLogSessionEvent(s, {
            type: 'history_success',
            sessionId: job.sessionId,
            requestId: job.requestId,
            kind: job.kind,
            lines: job.lines,
            nextCursor: job.nextCursor,
          })
        }
      } else if (roll < 0.85) {
        res = dispatchLogSessionEvent(s, { type: 'pause', sessionId: seed })
      } else if (roll < 0.93) {
        res = dispatchLogSessionEvent(s, { type: 'resume', sessionId: seed })
      } else if (s.nextCursor && !s.inFlightHistory && s.subState === 'subscribed') {
        res = dispatchLogSessionEvent(s, { type: 'load_earlier', sessionId: seed })
      }

      if (res) {
        s = res.session
        enqueueEffects(res.effects)
      }

      // 在每一步都断言三个核心不变量：
      const globalSeen = new Set()
      for (let i = 0; i < s.segments.length; i += 1) {
        const seg = s.segments[i]
        assert.ok(seg.lines.length > 0, '不允许出现空段')
        if (i > 0) {
          assert.ok(seg.gapBefore && seg.gapBefore.length > 0, '相邻两段之间必须带有缺口原因')
        }
        for (let j = 0; j < seg.lines.length; j += 1) {
          const curId = seg.lines[j].lineId
          assert.equal(globalSeen.has(curId), false, `出现重复行: ${curId}`)
          globalSeen.add(curId)

          if (j > 0) {
            const prevSeq = seqById.get(seg.lines[j - 1].lineId)
            const curSeq = seqById.get(curId)
            assert.ok(curSeq > prevSeq, `同一段内乱序 (${prevSeq} -> ${curSeq})`)
            // 断言同一段内相邻两行之间没有任何满足筛选条件却静默丢失的设备行
            for (let k = prevSeq + 1; k < curSeq; k += 1) {
              const skipped = deviceLines[k]
              const wouldMatch = matchesLogFilter(
                skipped.level,
                skipped.text,
                levelFilter,
                keyword,
              )
              assert.equal(
                wouldMatch,
                false,
                `同一段内存在静默缺行 seq=${k} (在 ${prevSeq} 与 ${curSeq} 之间)`,
              )
            }
          }
        }
      }

      // 验证渲染列表中的段间必定存在“此处有日志未显示”提示
      const rendered = buildDisplayItems(s.segments, s.tailGapWarning)
      const renderedIds = rendered.filter((x) => x.kind === 'line').map((x) => x.lineId)
      assert.equal(new Set(renderedIds).size, renderedIds.length, '渲染列表存在重复')
      for (let i = 1; i < s.segments.length; i += 1) {
        const prevTailIdx = rendered.findIndex(
          (x) => x.kind === 'line' && x.lineId === s.segments[i - 1].lines.at(-1).lineId,
        )
        const nextHeadIdx = rendered.findIndex(
          (x) => x.kind === 'line' && x.lineId === s.segments[i].lines[0].lineId,
        )
        assert.ok(
          prevTailIdx >= 0 && nextHeadIdx > prevTailIdx + 1 && rendered[prevTailIdx + 1].kind === 'gap',
          '渲染结果两段之间缺少缺口标记',
        )
      }
    }
  }
})

test('trafficTime 午夜切换夏令时（Africa/Cairo 2026-04-24）不回退至前一日', () => {
  // Africa/Cairo 在 2026-04-24 00:00:00 直接跳至 01:00:00（UTC+2 -> UTC+3），
  // 该自然日真实起点对应 2026-04-23T22:00:00.000Z，而非 21:00:00Z。
  const startMs = startOfCalendarDayInZoneMs(2026, 4, 24, 'Africa/Cairo')
  assert.equal(new Date(startMs).toISOString(), '2026-04-23T22:00:00.000Z')
  const nextDayMs = addDaysInZoneMs(startMs, 1, 'Africa/Cairo')
  assert.equal(new Date(nextDayMs).toISOString(), '2026-04-24T21:00:00.000Z')
})
