import test from 'node:test'
import assert from 'node:assert/strict'
import {
  SNAPSHOT_MIN_DELAY_MS,
  SNAPSHOT_MAX_DELAY_MS,
  createLogSession,
  dispatchLogSessionEvent,
} from './logSession.ts'
import { addDaysInZoneMs, startOfCalendarDayInZoneMs } from '../stats/trafficTime.ts'

// 完全独立于 logSession.ts 实现的过滤校验基准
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

function oracleMatches(rawLine, levelFilter, keyword) {
  if (levelFilter !== 'all') {
    const rank = ORACLE_RANK[String(rawLine.level ?? '').trim().toLowerCase()]
    if (rank === undefined || rank < ORACLE_RANK[levelFilter]) return false
  }
  const kw = keyword.trim().toLowerCase()
  return !kw || String(rawLine.text).toLowerCase().includes(kw)
}

function mkLine(seq, level = 'info', text = `line-${seq}`) {
  return {
    id: `f_${seq}`,
    time: new Date(1_700_000_000_000 + seq * 1000).toISOString(),
    level,
    text,
  }
}

function makeRange(fromSeq, toSeqInclusive, level = 'info') {
  const out = []
  for (let i = fromSeq; i <= toSeqInclusive; i += 1) out.push(mkLine(i, level))
  return out
}

function lineIdsOf(state) {
  return state.displayItems.filter((i) => i.kind === 'line').map((i) => i.lineId)
}

function hasGapItem(state) {
  return state.displayItems.some((i) => i.kind === 'gap')
}

test('反例1：首次加载期间断线、重连确认或 resync 后无任何新实时行，不完整提示始终保持直到当前代次补齐', () => {
  // 子用例 A：首次 subscribed -> snapshot#1 在途 -> 断线 -> 旧响应到达（不结束不完整状态）-> subscribed#2 -> 返回 [A, B]
  let t = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
  })
  assert.ok(hasGapItem(t.session), '初始尚未同步时应立即展示提示')

  t = dispatchLogSessionEvent(t.session, { type: 'subscribed', sessionId: 1 })
  let s = t.session
  const snap1 = t.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(snap1)

  // 断线后即使尚未有任何行，也要递增 dirtySeq、取消 #1 并保持可见断档提示
  const discRes = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId: 1 })
  s = discRes.session
  assert.ok(discRes.effects.some((e) => e.type === 'abort_request' && e.requestId === snap1.requestId))
  assert.ok(s.dirtySeq > s.cleanSeq && hasGapItem(s))

  // 若旧回调未被浏览器层完全拦截而到达，也因 requestId 被拒绝
  s = dispatchLogSessionEvent(s, {
    type: 'snapshot_success',
    sessionId: 1,
    requestId: snap1.requestId,
    lines: [mkLine(1, 'info', 'A')],
  }).session
  assert.ok(s.dirtySeq > s.cleanSeq && hasGapItem(s))
  assert.equal(lineIdsOf(s).length, 0)

  // 重连确认后不等待立即重发，返回 [A, B] 后无新实时行也完成同步并清除提示
  const sub2 = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 1 })
  s = sub2.session
  const snap2 = sub2.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(snap2 && snap2.requestId !== snap1.requestId)

  s = dispatchLogSessionEvent(s, {
    type: 'snapshot_success',
    sessionId: 1,
    requestId: snap2.requestId,
    lines: [mkLine(1, 'info', 'A'), mkLine(2, 'info', 'B')],
  }).session
  assert.equal(s.dirtySeq, s.cleanSeq)
  assert.equal(hasGapItem(s), false)
  assert.deepEqual(lineIdsOf(s), ['f_1', 'f_2'])

  // 子用例 B：首次加载期间收到 resync（无断线、之后也无实时行）
  let t2 = createLogSession({
    sessionId: 2,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
  })
  const firstReq = t2.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(firstReq)

  // 传输中发生 resync：dirtySeq + 1
  t2 = dispatchLogSessionEvent(t2.session, { type: 'resync', sessionId: 2 })
  assert.ok(t2.session.dirtySeq > firstReq.requestId)

  // 旧响应带回 [A]：由于请求发出后 dirtySeq 已变，提示必须保留且必须安排再查一次！
  const afterOld = dispatchLogSessionEvent(t2.session, {
    type: 'snapshot_success',
    sessionId: 2,
    requestId: firstReq.requestId,
    lines: [mkLine(1, 'info', 'A')],
  })
  s = afterOld.session
  assert.ok(s.dirtySeq > s.cleanSeq, 'resync 后的旧响应不得清除不完整状态')
  assert.ok(hasGapItem(s), 'resync 后即使没有后续实时行也必须保留可见提示')
  assert.ok(
    afterOld.effects.some((e) => e.type === 'schedule_snapshot' || e.type === 'fetch_snapshot'),
  )

  // 触发节流定时器并取回 [A, B] -> 最终消除提示
  if (s.snapshotTimerArmed) {
    const fired = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 })
    s = fired.session
    const nextReq = fired.effects.find((e) => e.type === 'fetch_snapshot')
    assert.ok(nextReq)
    s = dispatchLogSessionEvent(s, {
      type: 'snapshot_success',
      sessionId: 2,
      requestId: nextReq.requestId,
      lines: [mkLine(1, 'info', 'A'), mkLine(2, 'info', 'B')],
    }).session
  }
  assert.equal(s.dirtySeq, s.cleanSeq)
  assert.equal(hasGapItem(s), false)
  assert.deepEqual(lineIdsOf(s), ['f_1', 'f_2'])
})

test('反例2：A 与 [B, C] 替换置顶提示、后续积压实时流 [B, C, D] 去重拼接、以及发出前后 pending 判定', () => {
  // 场景 A：window=[A]，dropped>0 后快照返回 [B, C]（与 A 无共同 id）-> window 换成 [B, C] 并置顶提示“更早的日志请在历史中查看”
  let t = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
  })
  let s = dispatchLogSessionEvent(t.session, {
    type: 'snapshot_success',
    sessionId: 1,
    requestId: t.effects[0].requestId,
    lines: [mkLine(1, 'info', 'A')],
  }).session
  assert.deepEqual(lineIdsOf(s), ['f_1'])

  const dropRes = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [], dropped: 50 },
  })
  s = dropRes.session
  assert.ok(dropRes.effects.some((e) => e.type === 'schedule_snapshot' && e.delayMs >= 1000))
  const fireDrop = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 1 })
  s = fireDrop.session
  const snapBC = fireDrop.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(snapBC)

  // [B, C] 返回，且请求发出后又到达 [C, D]（C 在 H 中，D 在其后）
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [mkLine(2, 'info', 'B'), mkLine(3, 'info', 'C'), mkLine(4, 'info', 'D')], dropped: 0 },
  }).session

  s = dispatchLogSessionEvent(s, {
    type: 'snapshot_success',
    sessionId: 1,
    requestId: snapBC.requestId,
    lines: [mkLine(2, 'info', 'B'), mkLine(3, 'info', 'C')],
  }).session

  assert.equal(s.windowReplacedNotice, true)
  assert.equal(s.dirtySeq, s.cleanSeq)
  assert.equal(hasGapItem(s), false)
  // 绝不能画成 [A, D]，应为 [B, C, D]
  assert.deepEqual(lineIdsOf(s), ['f_2', 'f_3', 'f_4'])

  // 场景 B：发出后收到的行与 H 无一重合 -> 留 pending 并 dirtySeq+1 再查；下一次变为发出前收到，按规则 2/3 消解
  const t2 = createLogSession({
    sessionId: 2,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
  })
  const req1 = t2.effects[0]
  // 发出后到达 [3]（未进快照 H=[1, 2]）
  s = dispatchLogSessionEvent(t2.session, {
    type: 'realtime_chunk',
    sessionId: 2,
    chunk: { lines: [mkLine(3, 'info', 'C')], dropped: 0 },
  }).session
  const afterH1 = dispatchLogSessionEvent(s, {
    type: 'snapshot_success',
    sessionId: 2,
    requestId: req1.requestId,
    lines: [mkLine(1, 'info', 'A'), mkLine(2, 'info', 'B')],
  })
  s = afterH1.session
  assert.ok(s.dirtySeq > s.cleanSeq)
  assert.deepEqual(s.window.map((l) => l.lineId), ['f_1', 'f_2'])
  assert.deepEqual(s.pending.map((p) => p.line.lineId), ['f_3'])
  assert.ok(afterH1.effects.some((e) => e.type === 'schedule_snapshot'))

  const fired = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 })
  s = fired.session
  const req2 = fired.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(req2)
  // 第 2 次快照时 3 已是“发出前的行”，快照返回 [4, 5]（模拟中间又翻过），发出前不在 H 内的 [3] 被因果丢弃、window 换成 [4, 5]
  s = dispatchLogSessionEvent(s, {
    type: 'snapshot_success',
    sessionId: 2,
    requestId: req2.requestId,
    lines: [mkLine(4, 'info', 'D'), mkLine(5, 'info', 'E')],
  }).session
  assert.equal(s.dirtySeq, s.cleanSeq)
  assert.equal(s.windowReplacedNotice, true)
  assert.deepEqual(lineIdsOf(s), ['f_4', 'f_5'])
})

test('反例3：查看历史独立列表不受断线/重订阅/resync 影响，翻页失败与退出必定清 loading 并保留 cursor', () => {
  let s = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 4,
    alreadySubscribed: true,
  }).session

  const enterRes = dispatchLogSessionEvent(s, { type: 'enter_history', sessionId: 1 })
  s = enterRes.session
  assert.equal(s.viewMode, 'history')
  assert.equal(s.history.loading, true)
  const histReq1 = enterRes.effects.find((e) => e.type === 'fetch_history_page')
  assert.ok(histReq1 && histReq1.cursor === undefined)

  // 取回最新历史页 [5, 6]
  s = dispatchLogSessionEvent(s, {
    type: 'history_page_success',
    sessionId: 1,
    requestId: histReq1.requestId,
    lines: [mkLine(5), mkLine(6)],
    nextCursor: 'cur_4',
  }).session
  assert.equal(s.history.loading, false)
  assert.equal(s.history.nextCursor, 'cur_4')

  // 点击向前翻页
  const earlierRes = dispatchLogSessionEvent(s, { type: 'load_earlier_history', sessionId: 1 })
  s = earlierRes.session
  const histReq2 = earlierRes.effects.find((e) => e.type === 'fetch_history_page')
  assert.ok(histReq2 && histReq2.cursor === 'cur_4')
  assert.equal(s.history.loading, true)

  // 翻页途中实时连接断线、重新订阅、resync、收到实时块：不得取消或破坏历史翻页状态，实时窗口也在后台运行
  s = dispatchLogSessionEvent(s, { type: 'disconnected', sessionId: 1 }).session
  s = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 1 }).session
  s = dispatchLogSessionEvent(s, { type: 'resync', sessionId: 1 }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [mkLine(99, 'info', 'live-bg')], dropped: 0 },
  }).session
  assert.equal(s.history.inFlight?.requestId, histReq2.requestId)
  assert.equal(s.history.loading, true)

  // 历史翻页失败（如超时）：统一结束函数必须清除 loading，同时保留 cursor === 'cur_4' 供重试
  s = dispatchLogSessionEvent(s, {
    type: 'history_page_failure',
    sessionId: 1,
    requestId: histReq2.requestId,
    message: '超时',
  }).session
  assert.equal(s.history.loading, false)
  assert.equal(s.history.inFlight, null)
  assert.equal(s.history.nextCursor, 'cur_4')

  // 使用保留的 cursor 重试翻页并触发上限（maxLines=4 -> 裁剪较新端 [6]）
  const retryHist = dispatchLogSessionEvent(s, { type: 'load_earlier_history', sessionId: 1 })
  s = retryHist.session
  const histReq3 = retryHist.effects.find((e) => e.type === 'fetch_history_page')
  s = dispatchLogSessionEvent(s, {
    type: 'history_page_success',
    sessionId: 1,
    requestId: histReq3.requestId,
    lines: [mkLine(2), mkLine(3), mkLine(4)],
    nextCursor: 'cur_1',
  }).session
  assert.equal(s.history.trimmedNewest, true)
  assert.deepEqual(s.history.lines.map((l) => l.lineId), ['f_2', 'f_3', 'f_4', 'f_5'])

  // 回到实时：立即展现后台仍在维护的实时窗口
  const exitRes = dispatchLogSessionEvent(s, { type: 'exit_history', sessionId: 1 })
  s = exitRes.session
  assert.equal(s.viewMode, 'live')
  assert.ok(lineIdsOf(s).includes('f_99'))
})

test('暂停期间快照冻结、新增行数准确且变更上限标注恢复后生效，空页但带 next_cursor 按有效快照处理', () => {
  const init = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'error',
    keyword: '',
    maxLines: 5,
    alreadySubscribed: true,
  })
  let s = dispatchLogSessionEvent(init.session, {
    type: 'snapshot_success',
    sessionId: 1,
    requestId: init.effects[0].requestId,
    lines: [mkLine(1, 'error', 'E1')],
  }).session

  s = dispatchLogSessionEvent(s, { type: 'pause', sessionId: 1 }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { lines: [mkLine(2, 'info', 'I2'), mkLine(3, 'error', 'E3'), mkLine(4, 'error', 'E4')], dropped: 0 },
  }).session
  s = dispatchLogSessionEvent(s, { type: 'set_max_lines', sessionId: 1, maxLines: 2 }).session

  // 冻结显示仍只有 [E1]，底层仅留最新 2 条匹配行 [E3, E4]
  assert.deepEqual(lineIdsOf(s), ['f_1'])
  assert.equal(s.pausedNewCount, 2)
  assert.equal(s.maxLinesChangedWhilePaused, true)

  s = dispatchLogSessionEvent(s, { type: 'resume', sessionId: 1 }).session
  assert.deepEqual(lineIdsOf(s), ['f_3', 'f_4'])
  assert.equal(s.maxLinesChangedWhilePaused, false)

  // 独立历史空页 + next_cursor：合法结果，保留游标
  const hEnter = dispatchLogSessionEvent(s, { type: 'enter_history', sessionId: 1 })
  s = dispatchLogSessionEvent(hEnter.session, {
    type: 'history_page_success',
    sessionId: 1,
    requestId: hEnter.effects[0].requestId,
    lines: [],
    nextCursor: 'cur_200',
  }).session
  assert.equal(s.history.lines.length, 0)
  assert.equal(s.history.nextCursor, 'cur_200')
  assert.equal(s.history.error, null)
})

test('独立模拟设备随机乱序压测：校验单调无重、缺行必有提示、收敛至文件末尾、请求数与并发上界', () => {
  const LEVELS = ['trace', 'debug', 'info', 'Warning', 'ERR', 'fatal', '']
  const PAGE_LIMIT = 35
  const MAX_LINES = 60

  class SimulatedDevice {
    constructor(rand, levelFilter, keyword) {
      this.rand = rand
      this.levelFilter = levelFilter
      this.keyword = keyword
      this.fileLines = []
      this.wsConnected = false
      this.subValid = false
      this.subOffset = 0
      this.wsQueue = []
      this.snapshotQueue = []
      this.totalSnapshotsSent = 0
      this.inFlightSnapshots = 0
      this.append(30)
    }

    append(n) {
      for (let i = 0; i < n; i += 1) {
        const seq = this.fileLines.length
        this.fileLines.push({
          id: `dev_${seq}`,
          time: new Date(1_700_000_000_000 + seq * 50).toISOString(),
          level: LEVELS[seq % LEVELS.length],
          text: `Row_${seq}_${seq % 4 === 0 ? 'Match' : 'Other'}`,
        })
      }
    }

    subscribeFromDeviceTail() {
      this.wsConnected = true
      this.subValid = true
      // 按协议重新固定在当前文件尾，并作废旧缓存
      this.wsQueue = []
      this.subOffset = this.fileLines.length
    }

    disconnectDevice() {
      this.wsConnected = false
      this.subValid = false
      this.wsQueue = []
    }

    emitChunkToQueue() {
      if (!this.wsConnected || !this.subValid || this.subOffset >= this.fileLines.length) return
      let dropped = 0
      if (this.rand() < 0.25) {
        dropped = 1 + Math.floor(this.rand() * Math.max(1, this.fileLines.length - this.subOffset))
        this.subOffset = Math.min(this.fileLines.length, this.subOffset + dropped)
      }
      const take = Math.min(this.fileLines.length - this.subOffset, 1 + Math.floor(this.rand() * 6))
      const chunkLines = this.fileLines.slice(this.subOffset, this.subOffset + take)
      this.subOffset += take
      this.wsQueue.push({ lines: chunkLines, dropped })
    }

    queryLatestFilteredPage() {
      const matched = this.fileLines.filter((l) => oracleMatches(l, this.levelFilter, this.keyword))
      return matched.slice(-PAGE_LIMIT)
    }
  }

  function makePrng(seed) {
    let x = seed >>> 0
    return () => {
      x = (x * 1664525 + 1013904223) >>> 0
      return x / 4294967296
    }
  }

  for (const seed of [13, 42, 99, 2026]) {
    const rand = makePrng(seed)
    const levelFilter = seed === 42 ? 'warn' : 'all'
    const keyword = seed === 99 ? 'match' : ''
    const dev = new SimulatedDevice(rand, levelFilter, keyword)

    let session = createLogSession({
      sessionId: seed,
      instanceId: 'ins_sim',
      nodeOnline: true,
      levelFilter,
      keyword,
      maxLines: MAX_LINES,
      connected: false,
    }).session

    let activeSnapshotTimer = false
    let snapshotsCount = 0
    const MAX_STEPS = 160

    function processEffects(effects) {
      for (const ef of effects) {
        if (ef.type === 'cancel_snapshot_timer') {
          activeSnapshotTimer = false
        } else if (ef.type === 'schedule_snapshot') {
          assert.ok(ef.delayMs >= SNAPSHOT_MIN_DELAY_MS && ef.delayMs <= SNAPSHOT_MAX_DELAY_MS)
          activeSnapshotTimer = true
        } else if (ef.type === 'abort_request') {
          const j = dev.snapshotQueue.find((q) => q.requestId === ef.requestId)
          if (j) j.aborted = true
        } else if (ef.type === 'fetch_snapshot') {
          snapshotsCount += 1
          dev.inFlightSnapshots += 1
          // 在请求发送时刻（若设备还连着）模拟服务端读取当时最新一页，并保留可能迟到返回的响应体
          dev.snapshotQueue.push({
            requestId: ef.requestId,
            lines: dev.queryLatestFilteredPage(),
            aborted: false,
          })
        }
      }
    }

    const seqOf = (id) => Number(id.slice(4))

    function assertWindowInvariants(s) {
      assert.ok(
        dev.snapshotQueue.filter((q) => !q.aborted).length <= 1,
        '同一时刻在途有效快照请求不得超过 1 个',
      )
      const shownIds = lineIdsOf(s)
      assert.equal(new Set(shownIds).size, shownIds.length, '展示列表存在重复行')

      if (s.paused) return

      // 按 gap 拆分展示列表：无 gap 相隔的相邻两行之间不允许缺失任何匹配设备行
      const runs = []
      let cur = []
      for (const item of s.displayItems) {
        if (item.kind === 'gap') {
          if (cur.length > 0) {
            runs.push(cur)
            cur = []
          }
        } else {
          cur.push(item)
        }
      }
      if (cur.length > 0) runs.push(cur)

      // window 本体（runs[0] 若没有 pending 交错，校验文件单调与零静默缺行）
      for (let r = 0; r < runs.length; r += 1) {
        const run = runs[r]
        // 当存在提示条时，runs[0] 是 window；window 内部必须严格单调且零静默缺行
        const isPendingRun = r > 0 || (hasGapItem(s) && s.window.length === 0)
        if (!isPendingRun) {
          for (let i = 1; i < run.length; i += 1) {
            const a = seqOf(run[i - 1].lineId)
            const b = seqOf(run[i].lineId)
            assert.ok(b > a, `window 内乱序 ${a} -> ${b}`)
            for (let k = a + 1; k < b; k += 1) {
              assert.equal(
                oracleMatches(dev.fileLines[k], levelFilter, keyword),
                false,
                `window 相邻两行 (${a}..${b}) 之间缺少匹配行 seq=${k} 且无提示`,
              )
            }
          }
        }
      }
    }

    for (let step = 0; step < MAX_STEPS; step += 1) {
      if (rand() < 0.5) dev.append(1 + Math.floor(rand() * 5))
      if (rand() < 0.4) dev.emitChunkToQueue()

      const roll = rand()
      let tr = null
      if (!dev.wsConnected || roll < 0.14) {
        dev.subscribeFromDeviceTail()
        tr = dispatchLogSessionEvent(session, { type: 'subscribed', sessionId: seed })
      } else if (roll < 0.22) {
        dev.disconnectDevice()
        tr = dispatchLogSessionEvent(session, { type: 'disconnected', sessionId: seed })
      } else if (roll < 0.28) {
        tr = dispatchLogSessionEvent(session, { type: 'resync', sessionId: seed })
      } else if (roll < 0.56 && dev.wsQueue.length > 0) {
        const ch = dev.wsQueue.shift()
        tr = dispatchLogSessionEvent(session, { type: 'realtime_chunk', sessionId: seed, chunk: ch })
      } else if (roll < 0.8 && dev.snapshotQueue.length > 0) {
        const idx = Math.floor(rand() * dev.snapshotQueue.length)
        const resp = dev.snapshotQueue.splice(idx, 1)[0]
        if (!resp.aborted && rand() < 0.2) {
          tr = dispatchLogSessionEvent(session, {
            type: 'snapshot_failure',
            sessionId: seed,
            requestId: resp.requestId,
            message: '随机超时',
          })
        } else {
          tr = dispatchLogSessionEvent(session, {
            type: 'snapshot_success',
            sessionId: seed,
            requestId: resp.requestId,
            lines: resp.lines,
          })
        }
      } else if (roll < 0.87 && activeSnapshotTimer) {
        activeSnapshotTimer = false
        tr = dispatchLogSessionEvent(session, { type: 'snapshot_timer_fired', sessionId: seed })
      } else if (roll < 0.93) {
        tr = dispatchLogSessionEvent(session, { type: 'pause', sessionId: seed })
      } else {
        tr = dispatchLogSessionEvent(session, { type: 'resume', sessionId: seed })
      }

      if (tr) {
        session = tr.session
        processEffects(tr.effects)
      }
      assertWindowInvariants(session)
    }

    // 停止新事件，恢复运行、保证连上确认，冲刷所有挂起队列与节流定时器直至收敛
    dev.subscribeFromDeviceTail()
    let trEnd = dispatchLogSessionEvent(session, { type: 'resume', sessionId: seed })
    session = trEnd.session
    processEffects(trEnd.effects)
    trEnd = dispatchLogSessionEvent(session, { type: 'subscribed', sessionId: seed })
    session = trEnd.session
    processEffects(trEnd.effects)

    for (let settle = 0; settle < 30; settle += 1) {
      while (dev.wsQueue.length > 0) {
        const ch = dev.wsQueue.shift()
        const trWs = dispatchLogSessionEvent(session, {
          type: 'realtime_chunk',
          sessionId: seed,
          chunk: ch,
        })
        session = trWs.session
        processEffects(trWs.effects)
      }
      if (dev.snapshotQueue.length > 0) {
        const resp = dev.snapshotQueue.shift()
        const trHttp = dispatchLogSessionEvent(session, {
          type: 'snapshot_success',
          sessionId: seed,
          requestId: resp.requestId,
          lines: resp.lines,
        })
        session = trHttp.session
        processEffects(trHttp.effects)
        continue
      }
      if (activeSnapshotTimer) {
        activeSnapshotTimer = false
        const trTm = dispatchLogSessionEvent(session, {
          type: 'snapshot_timer_fired',
          sessionId: seed,
        })
        session = trTm.session
        processEffects(trTm.effects)
        continue
      }
      break
    }

    assertWindowInvariants(session)
    assert.equal(hasGapItem(session), false, '收敛后不应残留提示条')
    const expectedTail = dev
      .fileLines.filter((l) => oracleMatches(l, levelFilter, keyword))
      .slice(-PAGE_LIMIT)
      .map((l) => l.id)
    assert.deepEqual(
      lineIdsOf(session).slice(-expectedTail.length),
      expectedTail,
      '收敛后窗口末尾必须等于文件末尾匹配行',
    )
    assert.ok(snapshotsCount <= MAX_STEPS + 10, `请求次数超出上界: ${snapshotsCount}`)
  }
})

test('trafficTime 夏令时边界：午夜前跳、午夜回拨命中较晚午夜后修正与非午夜跳变', () => {
  // 1. 午夜 forward：Africa/Cairo 2026-04-24 00:00 -> 01:00
  const cairoSpring = startOfCalendarDayInZoneMs(2026, 4, 24, 'Africa/Cairo')
  assert.equal(new Date(cairoSpring).toISOString(), '2026-04-23T22:00:00.000Z')
  assert.equal(
    new Date(addDaysInZoneMs(cairoSpring, 1, 'Africa/Cairo')).toISOString(),
    '2026-04-24T21:00:00.000Z',
  )

  // 2. 可注入假时区：验证午夜回拨时迭代若先命中较晚的第二次 00:00（22:00Z），能回找更早的第一次 00:00（21:00Z）
  const pivotMs = Date.UTC(2026, 9, 29, 22, 0, 0) // 在该点从 UTC+3 回拨至 UTC+2
  const fakeFallBackParts = (ms) => {
    const offsetMs = ms < pivotMs ? 3 * 3_600_000 : 2 * 3_600_000
    const d = new Date(ms + offsetMs)
    return {
      year: d.getUTCFullYear(),
      month: d.getUTCMonth() + 1,
      day: d.getUTCDate(),
      hour: d.getUTCHours(),
      minute: d.getUTCMinutes(),
      second: d.getUTCSeconds(),
    }
  }
  const fakeFall = startOfCalendarDayInZoneMs(2026, 10, 30, 'Fake/FallBackMidnight', fakeFallBackParts)
  assert.equal(new Date(fakeFall).toISOString(), '2026-10-29T21:00:00.000Z')

  // 3. 午夜 fall-back：America/Havana 2024-11-03 01:00 -> 00:00
  const havanaFall = startOfCalendarDayInZoneMs(2024, 11, 3, 'America/Havana')
  assert.equal(new Date(havanaFall).toISOString(), '2024-11-03T04:00:00.000Z')

  // 4. 非午夜跳变：America/New_York 2026-03-08 02:00 -> 03:00
  const nySpring = startOfCalendarDayInZoneMs(2026, 3, 8, 'America/New_York')
  assert.equal(new Date(nySpring).toISOString(), '2026-03-08T05:00:00.000Z')
})
