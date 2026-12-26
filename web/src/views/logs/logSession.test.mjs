import test from 'node:test'
import assert from 'node:assert/strict'
import {
  SNAPSHOT_MAX_BACKOFF_MS,
  SNAPSHOT_MIN_INTERVAL_MS,
  createLogSession,
  createSnapshotThrottleMap,
  dispatchLogSessionEvent,
} from './logSession.ts'
import { addDaysInZoneMs, startOfCalendarDayInZoneMs } from '../stats/trafficTime.ts'

// 独立于实现的筛选 Oracle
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

function fmtPos(n) {
  return String(n).padStart(8, '0')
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
  return state.displayItems.filter((i) => i.kind === 'line').map((i) => i.lineId)
}

function hasGapItem(state) {
  return state.displayItems.some((i) => i.kind === 'gap')
}

test('阻塞1（反例）：HTTP 快照 [L2..L201] 先到达，WS 延迟送达更早的 [L1] 后按 pos 正确排序且消除断档', () => {
  const t0 = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 500,
    alreadySubscribed: true,
  })
  let s = t0.session
  const req1 = t0.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(req1)

  // HTTP 回到浏览器，返回 L2..L201，covered = [00000002, 00000202)
  const snapLines = Array.from({ length: 200 }, (_, i) => mkLine(i + 2, i + 2))
  s = dispatchLogSessionEvent(s, {
    type: 'snapshot_success',
    sessionId: 1,
    requestId: req1.requestId,
    posEpoch: 'ep_1',
    lines: snapLines,
    covered: { start: fmtPos(2), end: fmtPos(202) },
    nextCursor: 'cur_2',
  }).session
  assert.equal(s.rows.length, 200)
  assert.equal(hasGapItem(s), false)

  // 随后 WS 送达被缓存的更旧行 [L1]（covered=[00000001, 00000002)）以及重叠块 [L2..L4]（covered=[00000002, 00000005)）
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: {
      posEpoch: 'ep_1',
      lines: [mkLine(1, 1)],
      dropped: 0,
      covered: { start: fmtPos(1), end: fmtPos(2) },
    },
  }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: {
      posEpoch: 'ep_1',
      lines: [mkLine(2, 2), mkLine(3, 3), mkLine(4, 4)],
      dropped: 0,
      covered: { start: fmtPos(2), end: fmtPos(5) },
    },
  }).session

  const ids = lineIdsOf(s)
  assert.equal(ids.length, 201)
  assert.equal(ids[0], 'id_1')
  assert.equal(ids[1], 'id_2')
  assert.equal(ids[200], 'id_201')
  assert.equal(hasGapItem(s), false)
})

test('阻塞2（反例）：空页加游标不清空已有 A；covered!=null 最多 3 页兜底裁剪，covered=null 不推进不移出旧行', () => {
  let now = 10_000
  const clock = () => now
  const rt = { nowMs: clock }

  // 场景 A：已收到 A(pos=1)，最新页返回空页 + covered=[500, 600) + nextCursor；最多 3 页后仍未盖住，移出 A 并顶提示
  let s = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'error',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: clock,
  }).session
  let req = { requestId: 1 }

  // WS 先到达匹配的 A(pos=1)
  s = dispatchLogSessionEvent(
    s,
    {
      type: 'realtime_chunk',
      sessionId: 1,
      chunk: {
        posEpoch: 'ep_1',
        lines: [mkLine(1, 1, 'error', 'err-A')],
        dropped: 0,
        covered: { start: fmtPos(1), end: fmtPos(2) },
      },
    },
    rt,
  ).session

  // 第 1 页：最新页空页 + covered=[500, 600) + cur_500（不丢 A，触发第 2 页）
  let tr = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: req.requestId,
      posEpoch: 'ep_1',
      lines: [],
      covered: { start: fmtPos(500), end: fmtPos(600) },
      nextCursor: 'cur_500',
    },
    rt,
  )
  s = tr.session
  assert.ok(lineIdsOf(s).includes('id_1'), '第1页空页不得静默清掉 A')
  assert.ok(hasGapItem(s), 'A 与 [500,600) 之间必须显示断档提示')

  now += 1000
  tr = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 1 }, rt)
  s = tr.session
  req = tr.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(req.cursor, 'cur_500')

  // 第 2 页：空页 + covered=[300, 500) + cur_300（不丢 A）
  tr = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: req.requestId,
      posEpoch: 'ep_1',
      lines: [],
      covered: { start: fmtPos(300), end: fmtPos(500) },
      nextCursor: 'cur_300',
    },
    rt,
  )
  s = tr.session
  assert.ok(lineIdsOf(s).includes('id_1'))

  now += 1000
  tr = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 1 }, rt)
  s = tr.session
  req = tr.effects.find((e) => e.type === 'fetch_snapshot')
  assert.equal(req.cursor, 'cur_300')

  // 第 3 页：空页 + covered=[100, 300) + cur_100 -> 已达 3 页上限，移出断档前 A 并设置顶部提示“更早的日志请在历史中查看”
  s = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: req.requestId,
      posEpoch: 'ep_1',
      lines: [],
      covered: { start: fmtPos(100), end: fmtPos(300) },
      nextCursor: 'cur_100',
    },
    rt,
  ).session
  assert.equal(s.windowReplacedNotice, true)
  assert.deepEqual(lineIdsOf(s), [])
  assert.equal(hasGapItem(s), false)

  // 场景 B（修订 1）：covered=null + 游标 -> 不推进覆盖、不移出已有旧行，3 页用完保留提示并按退避再试
  now = 20_000
  let tB = createLogSession({
    sessionId: 2,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'error',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: clock,
  })
  let sB = tB.session
  let rB = tB.effects.find((e) => e.type === 'fetch_snapshot')
  sB = dispatchLogSessionEvent(
    sB,
    {
      type: 'realtime_chunk',
      sessionId: 2,
      chunk: {
        posEpoch: 'ep_1',
        lines: [mkLine(1, 1, 'error', 'keep-me')],
        dropped: 0,
        covered: { start: fmtPos(1), end: fmtPos(2) },
      },
    },
    rt,
  ).session

  for (let page = 1; page <= 3; page += 1) {
    tr = dispatchLogSessionEvent(
      sB,
      {
        type: 'snapshot_success',
        sessionId: 2,
        requestId: rB.requestId,
        posEpoch: 'ep_1',
        lines: [],
        covered: null,
        nextCursor: `cur_budget_${page}`,
      },
      rt,
    )
    sB = tr.session
    assert.ok(lineIdsOf(sB).includes('id_1'), 'covered=null 不得将已有行移出窗口')
    assert.ok(hasGapItem(sB), 'covered=null 必须继续保留尾部未确认提示')
    const sched = tr.effects.find((e) => e.type === 'schedule_snapshot')
    assert.ok(sched && sched.delayMs >= SNAPSHOT_MIN_INTERVAL_MS)
    if (page < 3) {
      now += sched.delayMs
      const fired = dispatchLogSessionEvent(sB, { type: 'snapshot_timer_fired', sessionId: 2 }, rt)
      sB = fired.session
      rB = fired.effects.find((e) => e.type === 'fetch_snapshot')
    }
  }
})

test('阻塞3：两次丢行中间无覆盖区间时，所有未覆盖相邻行前后均显示断档提示', () => {
  const t = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
  })
  let s = t.session
  // 首帧到达 A(pos=1, covered=[1,2))
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { posEpoch: 'ep_1', lines: [mkLine(1, 1)], dropped: 0, covered: { start: fmtPos(1), end: fmtPos(2) } },
  }).session
  // 再收丢行后到达 C(pos=3, covered=null) 与 D(pos=5, covered=null)
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { posEpoch: 'ep_1', lines: [mkLine(3, 3)], dropped: 1, covered: null },
  }).session
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { posEpoch: 'ep_1', lines: [mkLine(5, 5)], dropped: 1, covered: null },
  }).session

  assert.deepEqual(
    s.displayItems.map((i) => (i.kind === 'line' ? i.lineId : 'GAP')),
    ['id_1', 'GAP', 'id_3', 'GAP', 'id_5', 'GAP'],
  )
})

test('阻塞4 & 修订1/2：设备上下线与重启换 pos_epoch，保留独立历史并在历史遇到新 epoch 时停追提示；实时窗清空重补并忽略旧 epoch', () => {
  let now = 10_000
  const throttleMap = createSnapshotThrottleMap()
  const t = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: () => now,
    throttleMap,
  })
  let s = t.session
  // 实时加载 ep_1 的第 10..11 行
  s = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: t.effects[0].requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(10, 10), mkLine(11, 11)],
      covered: { start: fmtPos(10), end: fmtPos(12) },
      nextCursor: 'cur_9',
    },
    { nowMs: () => now, throttleMap },
  ).session

  // 进入独立历史，取第 1 页得到 cur_9，随后发起加载更早
  const h1 = dispatchLogSessionEvent(s, { type: 'enter_history', sessionId: 1 }, { nowMs: () => now, throttleMap })
  s = dispatchLogSessionEvent(
    h1.session,
    {
      type: 'history_page_success',
      sessionId: 1,
      requestId: h1.effects[0].requestId,
      posEpoch: 'ep_1',
      lines: [mkLine(8, 8), mkLine(9, 9)],
      nextCursor: 'cur_7',
    },
    { nowMs: () => now, throttleMap },
  ).session
  const h2 = dispatchLogSessionEvent(s, { type: 'load_earlier_history', sessionId: 1 }, { nowMs: () => now, throttleMap })
  s = h2.session
  const hReq2 = h2.effects.find((e) => e.type === 'fetch_history_page')

  // 设备离线 -> 恢复上线 -> 重订阅：历史列表、游标和在途请求必须完整保留！
  s = dispatchLogSessionEvent(
    s,
    { type: 'node_status_changed', sessionId: 1, online: false },
    { nowMs: () => now, throttleMap },
  ).session
  assert.equal(s.viewMode, 'history')
  assert.equal(s.history.nextCursor, 'cur_7')
  assert.equal(s.history.inFlight?.requestId, hReq2.requestId)
  assert.equal(s.history.lines.length, 2)

  now += 1_500
  s = dispatchLogSessionEvent(
    s,
    { type: 'node_status_changed', sessionId: 1, online: true },
    { nowMs: () => now, throttleMap },
  ).session
  const sub2 = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 1 }, { nowMs: () => now, throttleMap })
  s = sub2.session
  const snapNew = sub2.effects.find((e) => e.type === 'fetch_snapshot')
  assert.ok(snapNew)

  // 设备重启后换了 posEpoch='ep_2'：实时快照返回新 epoch 的行，旧 ep_1 实时窗口清空并换成 ep_2
  s = dispatchLogSessionEvent(
    s,
    {
      type: 'snapshot_success',
      sessionId: 1,
      requestId: snapNew.requestId,
      posEpoch: 'ep_2',
      lines: [mkLine(100, 1, 'info', 'restarted-ep2')],
      covered: { start: fmtPos(1), end: fmtPos(2) },
      nextCursor: null,
    },
    { nowMs: () => now, throttleMap },
  ).session
  assert.equal(s.posEpoch, 'ep_2')
  assert.deepEqual(lineIdsOf(s), ['id_100'])

  // 迟到的旧 epoch 'ep_1' 实时块必须直接忽略，不得混入 'ep_2' 窗口
  s = dispatchLogSessionEvent(s, {
    type: 'realtime_chunk',
    sessionId: 1,
    chunk: { posEpoch: 'ep_1', lines: [mkLine(12, 12)], dropped: 0, covered: { start: fmtPos(12), end: fmtPos(13) } },
  }).session
  assert.deepEqual(lineIdsOf(s), ['id_100'])

  // 历史翻页收到新 'ep_2' 时停止追加、清空游标并设 epochChangedNotice，保留已加载的 [8, 9]
  s = dispatchLogSessionEvent(s, {
    type: 'history_page_success',
    sessionId: 1,
    requestId: hReq2.requestId,
    posEpoch: 'ep_2',
    lines: [mkLine(100, 1)],
    nextCursor: 'cur_x',
  }).session
  assert.equal(s.history.epochChangedNotice, true)
  assert.equal(s.history.nextCursor, null)
  assert.deepEqual(s.history.lines.map((l) => l.lineId), ['id_8', 'id_9'])

  // 历史列表修改 maxLines 立即裁剪并标记 trimmedNewest
  s = dispatchLogSessionEvent(s, { type: 'set_max_lines', sessionId: 1, maxLines: 1 }).session
  assert.equal(s.history.trimmedNewest, true)
  assert.deepEqual(s.history.lines.map((l) => l.lineId), ['id_8'])
})

test('阻塞5 & 虚拟时钟节流：同实例筛选任意 1 秒内最多发出 1 次快照，手动重试/刷新/连续确认均受 1 秒硬约束', () => {
  let now = 50_000
  const clock = () => now
  const throttleMap = createSnapshotThrottleMap()
  const rt = { nowMs: clock, throttleMap }
  const sentTimes = []

  function recordEffects(effects) {
    for (const ef of effects) {
      if (ef.type === 'fetch_snapshot') sentTimes.push(now)
    }
  }

  let tr = createLogSession({
    sessionId: 1,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: clock,
    throttleMap,
  })
  recordEffects(tr.effects)
  let s = tr.session
  assert.equal(sentTimes.length, 1) // t=50_000 发出第 1 次

  // 50ms 后快速失败（failure #1）
  now += 50
  tr = dispatchLogSessionEvent(
    s,
    { type: 'snapshot_failure', sessionId: 1, requestId: tr.effects[0].requestId, message: 'fast-fail' },
    rt,
  )
  s = tr.session
  recordEffects(tr.effects)
  assert.equal(sentTimes.length, 1)

  // t=50_200 用户手动点击“重新补齐”，仍在 1 秒硬间隔与退避期之内，绝对不得立即发送！
  now = 50_200
  tr = dispatchLogSessionEvent(s, { type: 'retry_snapshot', sessionId: 1 }, rt)
  s = tr.session
  recordEffects(tr.effects)
  assert.equal(sentTimes.length, 1)

  // t=50_300 用户直接点击工具栏刷新（创建新会话 sessionId=2，同一实例与筛选），同样不得突破 1 秒间隔！
  now = 50_300
  tr = createLogSession({
    sessionId: 2,
    instanceId: 'ins_1',
    nodeOnline: true,
    levelFilter: 'all',
    keyword: '',
    maxLines: 200,
    alreadySubscribed: true,
    nowMs: clock,
    throttleMap,
  })
  s = tr.session
  recordEffects(tr.effects)
  assert.equal(sentTimes.length, 1, '刷新重建会话也不得突破 1 秒发送间隔')
  const sched = tr.effects.find((e) => e.type === 'schedule_snapshot')
  assert.ok(sched && sched.delayMs >= 700)

  // 连续重连确认（t=50_500）只清零失败退避，仍受 1 秒间隔保护；t=51_000 到点才发第 2 次
  now = 50_500
  tr = dispatchLogSessionEvent(s, { type: 'subscribed', sessionId: 2 }, rt)
  s = tr.session
  recordEffects(tr.effects)
  assert.equal(sentTimes.length, 1)

  now = 51_000
  tr = dispatchLogSessionEvent(s, { type: 'snapshot_timer_fired', sessionId: 2 }, rt)
  s = tr.session
  recordEffects(tr.effects)
  assert.equal(sentTimes.length, 2)

  // 断言任意两次发送时间间隔 >= 1000ms
  for (let i = 1; i < sentTimes.length; i += 1) {
    assert.ok(
      sentTimes[i] - sentTimes[i - 1] >= SNAPSHOT_MIN_INTERVAL_MS,
      `间隔不足 1000ms: ${sentTimes[i - 1]} -> ${sentTimes[i]}`,
    )
  }

  // 验证 logs.ended（由面板转为 subscribe_error）：进入 sub_error 后在收到新 subscribed 前不可清尾部提示
  tr = dispatchLogSessionEvent(
    s,
    { type: 'subscribe_error', sessionId: 2, message: 'logs_ended' },
    rt,
  )
  s = tr.session
  assert.equal(s.subState, 'sub_error')
  assert.ok(hasGapItem(s))
})

test('模拟设备（pos + covered + pos_epoch）三步交错压测：无内部豁免，校验全不变量与 1 秒窗口上界', () => {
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
      this.fileLines = [] // 按当前 epoch pos 严格递增
      this.historyOldEpochs = [] // 测试旧 epoch 迟到块/页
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
        const prevLine = this.fileLines[this.fileLines.length - 1]
        // 对齐 openapi LogLine.level：无级别行（如堆栈续行）继承上一条有级别行的级别
        const effectiveLevel = rawLevel || (prevLine ? prevLine.level : '')
        this.fileLines.push({
          id: `dev_${seq}`,
          pos: fmtPos(posNum),
          time: new Date(1_700_000_000_000 + seq * 50).toISOString(),
          level: effectiveLevel,
          text: `Msg_${seq}_${seq % 4 === 0 ? 'Hit' : 'Norm'}`,
        })
      }
    }

    rotateDropHead() {
      if (this.fileLines.length > 40) {
        this.fileLines.splice(0, 10)
      }
    }

    switchEpochRebuild() {
      this.historyOldEpochs.push({
        posEpoch: this.posEpoch,
        lines: [...this.fileLines],
      })
      this.epochNo += 1
      this.posEpoch = `ep_${this.epochNo}`
      this.nextPosNum = 1
      // 保留相同行内容但按当前文件顺序重编 pos
      const rebuilt = []
      for (const old of this.fileLines) {
        const posNum = this.nextPosNum
        this.nextPosNum += 1
        rebuilt.push({ ...old, pos: fmtPos(posNum) })
      }
      this.fileLines = rebuilt
      if (this.wsConnected) {
        this.subPos = fmtPos(this.nextPosNum)
      }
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
      const endNum = Number(slice[slice.length - 1].pos) + 1
      this.subPos = fmtPos(endNum)
      const covered =
        dropped > 0 ? null : { start: slice[0].pos, end: fmtPos(endNum) }
      this.wsQueue.push({ posEpoch: this.posEpoch, lines: slice, dropped, covered })
    }

    flushTailChunk() {
      if (!this.wsConnected || !this.subPos) return
      const pending = this.fileLines.filter((l) => l.pos >= this.subPos)
      if (pending.length === 0) return
      const endNum = Number(pending[pending.length - 1].pos) + 1
      this.subPos = fmtPos(endNum)
      this.wsQueue.push({
        posEpoch: this.posEpoch,
        lines: pending,
        dropped: 0,
        covered: { start: pending[0].pos, end: fmtPos(endNum) },
      })
    }

    // 设备取样（支持正常 covered 页、预算空页 + covered + cur、covered=null + cur）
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
      // 模拟扫描预算导致的 covered=null + cur 或空页 + covered + cur
      if (this.rand() < 0.12 && windowEndIdx > 2) {
        const curPos = this.fileLines[windowEndIdx - 1].pos
        return {
          posEpoch: epoch,
          lines: [],
          covered: null,
          nextCursor: curPos,
        }
      }
      const startIdx = Math.max(0, windowEndIdx - PAGE_LIMIT)
      const rawSlice = this.fileLines.slice(startIdx, windowEndIdx)
      const matched = rawSlice.filter((l) => oracleMatches(l, this.levelFilter, this.keyword))
      const startPos = rawSlice[0].pos
      const sliceEndPos = cursor ? this.fileLines[windowEndIdx]?.pos ?? endPos : endPos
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
    const keyword = seed === 99 ? 'hit' : ''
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
    // HTTP 请求拆分为三步：sentRequests（待设备取样） -> sampledResponses（待浏览器收包）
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

      if (s.paused) return

      // 检查同一 posEpoch 下相邻无提示两行严格递增且无静默缺漏
      const curPosMap = new Map(dev.fileLines.map((l) => [l.id, l]))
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

      for (const run of runs) {
        for (let i = 1; i < run.length; i += 1) {
          assert.ok(run[i].pos > run[i - 1].pos, `展示行 pos 未严格递增: ${run[i - 1].pos} -> ${run[i].pos}`)
          // 若两行都在当前设备文件当前 epoch 中，检查中间不能遗漏匹配行
          const a = curPosMap.get(run[i - 1].lineId)
          const b = curPosMap.get(run[i].lineId)
          if (a && b && a.pos === run[i - 1].pos && b.pos === run[i].pos) {
            for (const f of dev.fileLines) {
              if (f.pos > a.pos && f.pos < b.pos) {
                assert.equal(
                  oracleMatches(f, levelFilter, keyword),
                  false,
                  `无提示区间 (${a.pos}..${b.pos}) 缺失匹配行 ${f.id} (${f.pos})`,
                )
              }
            }
          }
        }
      }
    }

    for (let step = 0; step < 180; step += 1) {
      now += 100 + Math.floor(rand() * 400)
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
        // 第 2 步：设备在此时刻才对已发出的请求取样（三步交错！）
        const req = sentRequests.shift()
        const sampled = dev.samplePage(req.cursor)
        sampledResponses.push({ requestId: req.requestId, aborted: req.aborted, ...sampled })
      } else if (roll < 0.8 && sampledResponses.length > 0) {
        // 第 3 步：已取样的响应乱序返回到浏览器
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

    // 停流收敛（不注入新的 subscribed 确认，仅恢复暂停、把设备在停写前已产生但仍在推送队列里的尾部行刷完，让现有链路自然推进时钟）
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

    for (let settle = 0; settle < 40; settle += 1) {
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
    assert.ok(session.coveredIntervals.length <= 1, `seed=${seed} 收敛后不应存在多个不连续覆盖区间`)
    const allMatched = dev.fileLines
      .filter((l) => oracleMatches(l, levelFilter, keyword))
      .map((l) => l.id)
    const minTailFromLatestRawPage = dev.fileLines
      .slice(-PAGE_LIMIT)
      .filter((l) => oracleMatches(l, levelFilter, keyword))
      .map((l) => l.id)
    const actualIds = lineIdsOf(session)
    assert.ok(
      actualIds.length >= minTailFromLatestRawPage.length,
      `seed=${seed} 窗口行数(${actualIds.length})少于最新一页匹配行数(${minTailFromLatestRawPage.length})`,
    )
    assert.deepEqual(
      actualIds,
      allMatched.slice(-actualIds.length),
      `seed=${seed} 窗口行与文件末尾连续匹配行不一致`,
    )
    // 任意 1 秒内（相邻两次请求）最多 1 次快照请求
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

  const havanaFall = startOfCalendarDayInZoneMs(2024, 11, 3, 'America/Havana')
  assert.equal(new Date(havanaFall).toISOString(), '2024-11-03T04:00:00.000Z')

  const nySpring = startOfCalendarDayInZoneMs(2026, 3, 8, 'America/New_York')
  assert.equal(new Date(nySpring).toISOString(), '2026-03-08T05:00:00.000Z')
})
