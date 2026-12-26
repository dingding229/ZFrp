import test from 'node:test'
import assert from 'node:assert/strict'
import {
  MAX_OVERLAP_PROBE_PAGES,
  UNANCHORED_GAP_TEXT,
  createLogSession,
  dispatchLogSessionEvent,
} from './logSession.ts'
import { addDaysInZoneMs, startOfCalendarDayInZoneMs } from '../stats/trafficTime.ts'

// 完全独立于实现（不复用 logHelpers/logSession 的 matchesLogFilter 与 buildDisplayItems）的测试断言辅助
const ORACLE_LEVEL_RANK = {
  trace: 0,
  debug: 1,
  info: 2,
  warn: 3,
  warning: 3,
  error: 4,
  err: 4,
  fatal: 5,
}

function oracleMatches(rawLine, levelFilter, keyword) {
  if (levelFilter !== 'all') {
    const norm = String(rawLine.level ?? '').trim().toLowerCase()
    const rank = ORACLE_LEVEL_RANK[norm]
    const minRank = ORACLE_LEVEL_RANK[levelFilter]
    if (rank === undefined || rank < minRank) return false
  }
  const kw = keyword.trim().toLowerCase()
  if (kw && !String(rawLine.text).toLowerCase().includes(kw)) {
    return false
  }
  return true
}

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

function summarizeDisplay(state) {
  return state.displayItems.map((item) =>
    item.kind === 'line' ? item.lineId : `GAP:${item.text}`,
  )
}

test('阻塞1A：旧首次响应在重连确认前到达且后续无实时行，保留尾部缺口并重查补齐', () => {
  const init = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
  })
  let t = dispatchLogSessionEvent(init.session, { type: 'subscribed', sessionId: 1 })
  let s = t.session
  const req1 = t.effects.find((e) => e.type === 'fetch_history' && e.kind === 'initial')
  assert.ok(req1)

  // WS 断线，紧接着旧请求 1（[A]）在重连 subscribed 之前先到达，且期间写入了 B
  s = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId: 1 }).session
  assert.equal(s.subState, 'waiting_confirm')

  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: req1.requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info', 'A')],
    nextCursor: null,
  }).session

  // 旧响应不得结束首次加载，且必须在尾部保留可见缺口（即使无任何实时行）
  assert.equal(s.hasLoadedInitial, false)
  assert.deepEqual(
    s.displayItems.map((i) => i.kind),
    ['line', 'gap'],
  )
  assert.equal(s.displayItems[0].lineId, 'opaque_1')
  assert.ok(s.displayItems[1].text.includes('此处有日志未显示'))

  // 重连确认后重新拉取，返回 [A, B]，不再有新实时行也必须补齐并消除尾部缺口
  const recon = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 1 })
  s = recon.session
  const req2 = recon.effects.find((e) => e.type === 'fetch_history' && e.kind === 'initial')
  assert.ok(req2 && req2.requestId !== req1.requestId)

  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: req2.requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info', 'A'), mkLine(2, 'info', 'B')],
    nextCursor: null,
  }).session

  assert.equal(s.hasLoadedInitial, true)
  assert.deepEqual(summarizeDisplay(s), ['opaque_1', 'opaque_2'])
})

test('阻塞1B：重连确认先到，旧首次响应迟到被取消并彻底忽略，仅新代次响应完成首次加载', () => {
  let s = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
  }).session

  const sub1 = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 1 })
  s = sub1.session
  const req1 = sub1.effects.find((e) => e.type === 'fetch_history')
  assert.ok(req1)

  s = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId: 1 }).session

  // 重连 subscribed 到达时，req1 仍在途 -> 必须发出 abort_request 并重发新代次 req2
  const sub2 = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 1 })
  s = sub2.session
  assert.ok(
    sub2.effects.some((e) => e.type === 'abort_request' && e.requestId === req1.requestId),
    '新确认代次应主动取消旧代次首次查询',
  )
  const req2 = sub2.effects.find((e) => e.type === 'fetch_history' && e.kind === 'initial')
  assert.ok(req2 && req2.requestId !== req1.requestId)

  // req1 迟到返回仅包含 [A]：必须完全忽略，不能结束首次加载
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: req1.requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info', 'A')],
    nextCursor: null,
  }).session
  assert.equal(s.hasLoadedInitial, false)
  assert.equal(s.displayItems.length, 0)

  // req2 返回 [A, B]（重连后无实时行）-> 仅当前代次完成首次加载
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: req2.requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info', 'A'), mkLine(2, 'info', 'B')],
    nextCursor: null,
  }).session
  assert.equal(s.hasLoadedInitial, true)
  assert.deepEqual(summarizeDisplay(s), ['opaque_1', 'opaque_2'])
})

test('阻塞2A（A,B,C 延迟响应）：无共同 ID 时两区块分开并明确提示先后与缺行未知，且上限裁剪不挤掉最新实时行', () => {
  const init = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 2,
    alreadySubscribed: true,
  })
  let s = init.session
  const reqInit = init.effects.find((e) => e.type === 'fetch_history')

  // 服务器返回 [A, B] 途中，实时 WS 先送达最新行 [C]
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [mkLine(3, 'info', 'C')], dropped: 0 },
  }).session

  // 随后历史 [A, B] 返回（无更多翻页游标，与 [C] 无共同 ID）
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: reqInit.requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info', 'A'), mkLine(2, 'info', 'B')],
    nextCursor: null,
  }).session

  // 1) 不得把 [C] 放到 [A,B] 前面当作 C -> A,B
  // 2) 必须显式包含“两段之间的先后和是否缺行无法确认”
  // 3) maxLines=2 裁剪时优先裁历史区块 [A]，绝不挤掉最新实时行 [C]
  assert.ok(
    s.displayItems.some(
      (i) => i.kind === 'gap' && i.text.includes('两段之间的先后和是否缺行无法确认'),
    ),
    `缺少不确定提示: ${JSON.stringify(summarizeDisplay(s))}`,
  )
  const shownLineIds = s.displayItems.filter((i) => i.kind === 'line').map((i) => i.lineId)
  assert.deepEqual(shownLineIds, ['opaque_2', 'opaque_3'])
})

test('阻塞2B（历史确实较新反例）：先向前回溯寻找共同 ID；超出上限仍未重合时分两区块保留并保护最新实时行', () => {
  // 子场景 1：回溯 2 页找到共同 ID（[X, Y] 实时 -> 突发跳过多行 -> 补齐 [Z3, Z4] -> 回溯找到 Y -> 成功拼接）
  let t = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let s = t.session
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: t.effects[0].requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info', 'X'), mkLine(2, 'info', 'Y')],
    nextCursor: null,
  }).session

  const dropRes = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [], dropped: 50 },
  })
  s = dropRes.session
  // 纯丢行无匹配行时，立即展示尾部缺口提示
  assert.ok(s.displayItems.some((i) => i.kind === 'gap' && i.text.includes('限速丢弃 50 行')))

  const reqGap = dropRes.effects.find((e) => e.type === 'fetch_history' && e.kind === 'gap_fill')
  // 最新一页 [5, 6]，无重合但带向前游标
  const p1 = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: reqGap.requestId,
    kind: 'gap_fill',
    lines: [mkLine(5, 'info'), mkLine(6, 'info')],
    nextCursor: 'cur_p2',
  })
  s = p1.session
  const probeReq = p1.effects.find((e) => e.type === 'fetch_history' && e.kind === 'probe_overlap')
  assert.ok(probeReq, '无重叠时应有上限地向前分页找共同 ID')

  // 向前翻一页找到 [2(Y), 3, 4] -> 与 [1(X), 2(Y)] 及 [5, 6] 全部拼接成一段！
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 1,
    requestId: probeReq.requestId,
    kind: 'probe_overlap',
    lines: [mkLine(2, 'info', 'Y'), mkLine(3, 'info'), mkLine(4, 'info')],
    nextCursor: 'cur_p0',
  }).session
  assert.equal(s.segments.length, 1)
  assert.equal(s.unanchoredHistory.length, 0)
  assert.deepEqual(
    s.displayItems.filter((i) => i.kind === 'line').map((i) => i.lineId),
    ['opaque_1', 'opaque_2', 'opaque_3', 'opaque_4', 'opaque_5', 'opaque_6'],
  )

  // 子场景 2：超出探测上限（MAX_OVERLAP_PROBE_PAGES = 3）仍找不到共同 ID -> 分成两区块且不挤掉最新实时行
  t = createLogSession({
    sessionId: 2,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 5,
    alreadySubscribed: true,
  })
  s = t.session
  s = dispatchLogSessionEvent(s, {
    type: 'history_success',
    sessionId: 2,
    requestId: t.effects[0].requestId,
    kind: 'initial',
    lines: [mkLine(1, 'info'), mkLine(2, 'info')],
    nextCursor: null,
  }).session

  const d2 = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 2,
    chunk: { lines: [], dropped: 500 },
  })
  s = d2.session
  let curReq = d2.effects.find((e) => e.type === 'fetch_history')
  // 共 3 页均未撞上 1..2（实际是更晚近的历史 900..905）
  for (let p = 0; p < MAX_OVERLAP_PROBE_PAGES; p += 1) {
    const base = 905 - p * 2 - 1
    const nextRes = dispatchLogSessionEvent(s, {
      type: 'history_success',
      sessionId: 2,
      requestId: curReq.requestId,
      kind: curReq.kind,
      lines: [mkLine(base, 'info'), mkLine(base + 1, 'info')],
      nextCursor: `cur_deep_${p + 1}`,
    })
    s = nextRes.session
    curReq = nextRes.effects.find((e) => e.type === 'fetch_history' && e.kind === 'probe_overlap')
    if (p < MAX_OVERLAP_PROBE_PAGES - 1) {
      assert.ok(curReq)
    } else {
      assert.equal(curReq, undefined, '达到探测页数上限后停止继续向前回溯')
    }
  }
  assert.ok(
    s.displayItems.some(
      (i) => i.kind === 'gap' && i.text.includes(UNANCHORED_GAP_TEXT),
    ),
  )
  // 即使历史页到达了较多行，最新实时行 999 仍保留在窗口中且不被挤出
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 2,
    chunk: { lines: [mkLine(999, 'error', 'newest-live')], dropped: 0 },
  }).session
  const finalLineIds = s.displayItems.filter((i) => i.kind === 'line').map((i) => i.lineId)
  assert.ok(finalLineIds.includes('opaque_999'), '最新实时行不得被未衔接历史挤掉')
})

test('阻塞3：历史请求超时释放补齐槽、保留缺口且可重试；切换会话后旧回调不影响新会话', () => {
  const init = createLogSession({
    sessionId: 1,
    instanceId: 'ins_A',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let s1 = init.session
  const reqInit = init.effects[0]
  s1 = dispatchLogSessionEvent(s1, {
    type: 'history_success',
    sessionId: 1,
    requestId: reqInit.requestId,
    kind: 'initial',
    lines: makeRange(1, 3),
    nextCursor: null,
  }).session

  // 触发限速丢行 -> gap_fill（requestId 递增）-> 发生超时失败
  const dropRes = dispatchLogSessionEvent(s1, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [], dropped: 10 },
  })
  s1 = dropRes.session
  const gapReq1 = dropRes.effects.find((e) => e.type === 'fetch_history' && e.kind === 'gap_fill')
  assert.ok(gapReq1)

  s1 = dispatchLogSessionEvent(s1, {
    type: 'history_failure',
    sessionId: 1,
    requestId: gapReq1.requestId,
    kind: 'gap_fill',
    message: '历史日志请求超时（15 秒），请重试',
  }).session

  // 超时后补齐槽必须释放、保留补齐失败缺口，且点击“重试补齐”可继续发起下一轮
  assert.equal(s1.inFlightHistory, null)
  assert.ok(s1.displayItems.some((i) => i.kind === 'gap' && i.text.includes('超时')))

  const retryRes = dispatchLogSessionEvent(s1, { type: 'retry_gap_fill', sessionId: 1 })
  s1 = retryRes.session
  const gapReq2 = retryRes.effects.find((e) => e.type === 'fetch_history' && e.kind === 'gap_fill')
  assert.ok(gapReq2)

  // 此时切到会话 2（requestId 也从 1 开始），会话 1 的迟到失败或成功均不得影响会话 2
  const s2Init = createLogSession({
    sessionId: 2,
    instanceId: 'ins_B',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 3000,
    alreadySubscribed: true,
  })
  let s2 = s2Init.session
  const s2Req1 = s2Init.effects[0]
  assert.equal(s2Req1.requestId, 1)

  // 模拟会话 1 遗留请求（例如 requestId 也是 1 或 gapReq2）迟到回调落入会话 2
  s2 = dispatchLogSessionEvent(s2, {
    type: 'history_failure',
    sessionId: 1,
    requestId: 1,
    kind: 'initial',
    message: 'stale timeout',
  }).session
  assert.equal(s2.logsError, null)
  assert.equal(s2.inFlightHistory?.requestId, 1)

  // 会话 2 自己的请求返回正常结果
  s2 = dispatchLogSessionEvent(s2, {
    type: 'history_success',
    sessionId: 2,
    requestId: s2Req1.requestId,
    kind: 'initial',
    lines: [mkLine(700, 'info', 'session2-ok')],
    nextCursor: null,
  }).session
  assert.deepEqual(summarizeDisplay(s2), ['opaque_700'])
})

test('N1/N3/级别别名与随机事件顺序压测：独立 oracle 校验段内与段间不变量及无静默丢行', () => {
  // 1) 级别别名与大小写过滤独立校验
  const aliasLines = [
    mkLine(1, 'TRACE', 't1'),
    mkLine(2, 'Warning', 'WARN-case'),
    mkLine(3, 'FATAL', 'fatal-case'),
    mkLine(4, '', 'unleveled'),
    mkLine(5, 'err', 'err-case'),
  ]
  const warnSession = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'warn',
    keyword: 'case',
    maxLines: 100,
    alreadySubscribed: true,
  })
  const wRes = dispatchLogSessionEvent(warnSession.session, {
    type: 'history_success',
    sessionId: 1,
    requestId: warnSession.effects[0].requestId,
    kind: 'initial',
    lines: aliasLines,
    nextCursor: null,
  }).session
  const actualIds = wRes.displayItems.filter((i) => i.kind === 'line').map((i) => i.lineId)
  const expectedIds = aliasLines
    .filter((l) => oracleMatches(l, 'warn', 'case'))
    .map((l) => l.id)
  assert.deepEqual(actualIds, expectedIds)

  // 2) 多会话 + 随机乱序事件压测
  const levels = ['trace', 'debug', 'info', 'Warning', 'ERR', 'fatal', '']
  const totalDeviceLines = 220
  const deviceLines = Array.from({ length: totalDeviceLines }, (_, idx) => ({
    id: `dev_${idx}`,
    time: new Date(1_700_000_000_000 + idx * 100).toISOString(),
    level: levels[idx % levels.length],
    text: `Msg_${idx}_${idx % 5 === 0 ? 'Timeout' : 'Normal'}`,
  }))
  const seqById = new Map(deviceLines.map((l, idx) => [l.id, idx]))

  function makePrng(seed) {
    let x = seed >>> 0
    return () => {
      x = (x * 1664525 + 1013904223) >>> 0
      return x / 4294967296
    }
  }

  for (const seed of [17, 42, 99, 777]) {
    const rand = makePrng(seed)
    let sessionId = seed * 10
    let levelFilter = seed === 42 ? 'warn' : 'all'
    let keyword = seed === 99 ? 'timeout' : ''

    let cursorPos = 30
    let subOffset = cursorPos
    let subConfirmed = false
    const pendingHttp = []
    let expectedInSessionIds = new Set()

    let s = createLogSession({
      sessionId,
      instanceId: 'ins_rand',
      nodeOnline: true,
      levelFilter,
      keyword,
      maxLines: 75,
    }).session

    function enqueueEffects(effects) {
      for (const ef of effects) {
        if (ef.type === 'abort_request') {
          const idx = pendingHttp.findIndex(
            (j) => j.sessionId === ef.sessionId && j.requestId === ef.requestId,
          )
          // 故意有 50% 概率保留已被取消请求的延迟响应，验证旧代次/旧会话绝不污染当前状态
          if (idx >= 0 && rand() < 0.5) pendingHttp.splice(idx, 1)
          continue
        }
        if (ef.type === 'abort_requests') continue
        if (ef.type === 'fetch_history') {
          let sliceStart
          let sliceEnd
          if (ef.kind === 'earlier' || ef.kind === 'probe_overlap') {
            const cur = Number(ef.cursor)
            sliceStart = Math.max(0, cur - 25)
            sliceEnd = cur
          } else {
            sliceEnd = Math.min(totalDeviceLines, cursorPos + Math.floor(rand() * 8))
            cursorPos = Math.max(cursorPos, sliceEnd)
            sliceStart = Math.max(0, sliceEnd - 40)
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

    for (let step = 0; step < 150; step += 1) {
      cursorPos = Math.min(totalDeviceLines, cursorPos + Math.floor(rand() * 5))
      const roll = rand()
      let res = null

      if (roll < 0.04) {
        // 切换筛选条件新建会话
        sessionId += 1
        levelFilter = levelFilter === 'all' ? 'warn' : 'all'
        expectedInSessionIds = new Set()
        const created = createLogSession({
          sessionId,
          instanceId: 'ins_rand',
          nodeOnline: true,
          levelFilter,
          keyword,
          maxLines: 75,
          alreadySubscribed: subConfirmed,
        })
        s = created.session
        enqueueEffects(created.effects)
      } else if (!subConfirmed || roll < 0.16) {
        subConfirmed = true
        // 按照协议，重订阅重新固定在当前末尾读取位置并清空之前缓存
        subOffset = Math.min(cursorPos, subOffset + Math.floor(rand() * 6))
        res = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId })
      } else if (roll < 0.24) {
        subConfirmed = false
        subOffset = Math.min(cursorPos, subOffset + Math.floor(rand() * 10))
        res = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId })
      } else if (roll < 0.3) {
        res = dispatchLogSessionEvent(s, { type: 'resync', sessionId })
      } else if (roll < 0.56 && subOffset < cursorPos) {
        const dropCount = rand() < 0.28 ? 1 + Math.floor(rand() * 5) : 0
        subOffset = Math.min(cursorPos, subOffset + dropCount)
        const take = Math.min(cursorPos - subOffset, 1 + Math.floor(rand() * 7))
        const chunkLines = deviceLines.slice(subOffset, subOffset + take)
        subOffset += take
        const wasHistoryMode = s.historyMode
        res = dispatchLogSessionEvent(s, {
          type: 'realtime_chunk',
          sessionId,
          chunk: { lines: chunkLines, dropped: dropCount },
        })
        if (!wasHistoryMode) {
          for (const l of chunkLines) {
            if (oracleMatches(l, levelFilter, keyword)) expectedInSessionIds.add(l.id)
          }
        }
      } else if (roll < 0.8 && pendingHttp.length > 0) {
        const idx = Math.floor(rand() * pendingHttp.length)
        const job = pendingHttp.splice(idx, 1)[0]
        if (rand() < 0.2) {
          res = dispatchLogSessionEvent(s, {
            type: 'history_failure',
            sessionId: job.sessionId,
            requestId: job.requestId,
            kind: job.kind,
            message: '模拟超时或错误',
          })
        } else {
          const accepted =
            job.sessionId === s.sessionId &&
            s.inFlightHistory &&
            s.inFlightHistory.requestId === job.requestId
          res = dispatchLogSessionEvent(s, {
            type: 'history_success',
            sessionId: job.sessionId,
            requestId: job.requestId,
            kind: job.kind,
            lines: job.lines,
            nextCursor: job.nextCursor,
          })
          if (accepted) {
            for (const l of job.lines) {
              if (oracleMatches(l, levelFilter, keyword)) expectedInSessionIds.add(l.id)
            }
          }
        }
      } else if (roll < 0.87) {
        res = dispatchLogSessionEvent(s, { type: 'pause', sessionId })
      } else if (roll < 0.94) {
        res = dispatchLogSessionEvent(s, { type: 'resume', sessionId })
      } else if (s.nextCursor && !s.inFlightHistory && s.subState === 'subscribed') {
        res = dispatchLogSessionEvent(s, { type: 'load_earlier', sessionId })
      }

      if (res) {
        s = res.session
        enqueueEffects(res.effects)
      }

      // 直接检查真实的 s.displayItems（暂停时检验冻结快照不越界、非暂停时检验实时渲染）：
      const rendered = s.displayItems
      const lineItems = rendered.filter((x) => x.kind === 'line')
      const renderedLineIds = lineItems.map((x) => x.lineId)
      assert.equal(
        new Set(renderedLineIds).size,
        renderedLineIds.length,
        '真实 displayItems 中出现重复行',
      )

      if (!s.paused) {
        // 断言同一区块内部各段之间及段内顺序、零静默缺行：
        // 将 displayItems 按 GAP 拆成展示段
        const displayRuns = []
        let curRun = []
        for (const item of rendered) {
          if (item.kind === 'gap') {
            if (curRun.length > 0) {
              displayRuns.push(curRun)
              curRun = []
            }
          } else {
            curRun.push(item)
          }
        }
        if (curRun.length > 0) displayRuns.push(curRun)

        for (const run of displayRuns) {
          for (let j = 1; j < run.length; j += 1) {
            const prevSeq = seqById.get(run[j - 1].lineId)
            const curSeq = seqById.get(run[j].lineId)
            assert.ok(curSeq > prevSeq, `渲染连续段内逆序 (${prevSeq} -> ${curSeq})`)
            // 使用独立 oracle 断言连续段内部绝无静默丢失匹配行
            for (let k = prevSeq + 1; k < curSeq; k += 1) {
              assert.equal(
                oracleMatches(deviceLines[k], levelFilter, keyword),
                false,
                `渲染连续段内存在静默丢行 seq=${k} (${prevSeq}..${curSeq})`,
              )
            }
          }
        }

        // 断言同一时间线内段与段之间严格递增（段间顺序不倒序）
        for (let si = 1; si < s.segments.length; si += 1) {
          const prevTail = seqById.get(s.segments[si - 1].lines.at(-1).lineId)
          const nextHead = seqById.get(s.segments[si].lines[0].lineId)
          assert.ok(nextHead > prevTail, `段间顺序倒序 (${prevTail} -> ${nextHead})`)
        }
        if (s.unanchoredHistory.length > 0 && s.segments.length > 0) {
          assert.ok(
            rendered.some((x) => x.kind === 'gap' && x.text.includes('两段之间的先后和是否缺行无法确认')),
            '历史与实时并存两区块时必须展示不确定提示',
          )
        }
        // 断言“输入的行没有无提示丢失”：所有曾进入本会话的有效匹配行要么还在展示列表中，要么已有明确上限裁剪/翻看裁剪提示
        const presentIds = new Set(renderedLineIds)
        for (const eid of expectedInSessionIds) {
          if (!presentIds.has(eid)) {
            assert.ok(
              s.truncatedAtTop ||
                s.historyMode ||
                rendered.some((x) => x.kind === 'gap' && x.text.includes('上限')),
              `输入行 ${eid} 无提示丢失`,
            )
          }
        }
      }
    }
  }
})

test('trafficTime 夏令时边界：Africa/Cairo 午夜前跳、America/Havana 午夜回拨、America/New_York 非午夜跳变', () => {
  // 1. 午夜 forward（00:00 -> 01:00）
  const cairoStart = startOfCalendarDayInZoneMs(2026, 4, 24, 'Africa/Cairo')
  assert.equal(new Date(cairoStart).toISOString(), '2026-04-23T22:00:00.000Z')
  assert.equal(new Date(addDaysInZoneMs(cairoStart, 1, 'Africa/Cairo')).toISOString(), '2026-04-24T21:00:00.000Z')

  // 2. 午夜 fall-back（America/Havana 2024-11-03 01:00 回拨至 00:00，存在两个 00:00，起点应取较早的 CDT 00:00 = 04:00Z）
  const havanaStart = startOfCalendarDayInZoneMs(2024, 11, 3, 'America/Havana')
  assert.equal(new Date(havanaStart).toISOString(), '2024-11-03T04:00:00.000Z')

  // 3. 非午夜 DST（America/New_York 2026-03-08 02:00 跳 03:00）
  const nyStart = startOfCalendarDayInZoneMs(2026, 3, 8, 'America/New_York')
  assert.equal(new Date(nyStart).toISOString(), '2026-03-08T05:00:00.000Z')
})
