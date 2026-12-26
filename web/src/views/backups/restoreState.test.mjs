import test from 'node:test'
import assert from 'node:assert/strict'
import {
  acquireUnauthorizedSuspension,
  isUnauthorizedRedirectSuspended,
} from '../../api/unauthorizedGuard.ts'
import {
  classifyAuthMeResponse,
  classifyReadyResponse,
  createRecoveryEvaluator,
  createTwoStageTimeout,
  createUploadTracker,
  evaluateRecoveryStep,
  markUploadAborted,
  markUploadFinished,
  markUploadNetworkFailure,
  resolveRecoveryTimeout,
  resolveUploadHttpOutcome,
  SERVER_PROCESSING_TIMEOUT_MS,
  UPLOAD_TRANSFER_TIMEOUT_MS,
  verifyZfrpErrorResponse,
} from './restoreState.ts'

function createFakeClock() {
  let nowMs = 0
  let nextId = 1
  const tasks = new Map()
  return {
    scheduler: {
      setTimeout(fn, ms) {
        const id = nextId++
        tasks.set(id, { at: nowMs + ms, fn })
        return id
      },
      clearTimeout(id) {
        tasks.delete(id)
      },
    },
    advanceBy(ms) {
      const target = nowMs + ms
      while (true) {
        let earliestId = null
        let earliestTask = null
        for (const [id, task] of tasks.entries()) {
          if (task.at <= target && (!earliestTask || task.at < earliestTask.at)) {
            earliestId = id
            earliestTask = task
          }
        }
        if (!earliestTask) break
        tasks.delete(earliestId)
        nowMs = earliestTask.at
        earliestTask.fn()
      }
      nowMs = target
    },
    activeCount() {
      return tasks.size
    },
  }
}

function zfrpReady() {
  return classifyReadyResponse({
    status: 200,
    contentType: 'application/json; charset=utf-8',
    requestIdHeader: 'req_ready_1',
    bodyText: JSON.stringify({ status: 'ready' }),
  })
}

function zfrpNotReady() {
  return classifyReadyResponse({
    status: 503,
    contentType: 'application/json',
    requestIdHeader: 'req_not_ready_1',
    bodyText: JSON.stringify({
      error: { code: 'not_ready', message: '服务尚未就绪', request_id: 'req_not_ready_1' },
    }),
  })
}

function zfrpSessionRejected(reqId = 'req_401_zfrp') {
  return classifyAuthMeResponse({
    status: 401,
    contentType: 'application/json',
    requestIdHeader: reqId,
    bodyText: JSON.stringify({
      error: { code: 'unauthorized', message: '请先登录', request_id: reqId },
    }),
  })
}

function zfrpSessionValid() {
  return classifyAuthMeResponse({
    status: 200,
    contentType: 'application/json',
    requestIdHeader: 'req_me_1',
    bodyText: JSON.stringify({ username: 'admin', totp_enabled: true }),
  })
}

test('两段超时设置：上传 14 分钟后服务器再处理 10 分钟（共 24 分钟）不被客户端中断', () => {
  assert.equal(UPLOAD_TRANSFER_TIMEOUT_MS, 16 * 60 * 1000)
  assert.equal(SERVER_PROCESSING_TIMEOUT_MS, 20 * 60 * 1000)

  const clock = createFakeClock()
  let timedOut = false
  const ctrl = createTwoStageTimeout(clock.scheduler)

  ctrl.startTransfer(() => {
    timedOut = true
  })
  clock.advanceBy(14 * 60 * 1000)
  assert.equal(timedOut, false)

  // 上传结束：清掉上传计时器并重新起算 20 分钟服务端处理计时器
  ctrl.onUploadFinished(() => {
    timedOut = true
  })
  clock.advanceBy(10 * 60 * 1000)
  assert.equal(timedOut, false, '14m upload + 10m server processing must NOT timeout')
  ctrl.clear()
  assert.equal(clock.activeCount(), 0)
})

test('两段超时各自在超过 16 分钟传输或超过 20 分钟处理时触发', () => {
  const clock1 = createFakeClock()
  let transferTimedOut = false
  const ctrl1 = createTwoStageTimeout(clock1.scheduler)
  ctrl1.startTransfer(() => {
    transferTimedOut = true
  })
  clock1.advanceBy(16 * 60 * 1000)
  assert.equal(transferTimedOut, true)

  const clock2 = createFakeClock()
  let procTimedOut = false
  const ctrl2 = createTwoStageTimeout(clock2.scheduler)
  ctrl2.startTransfer(() => {
    procTimedOut = true
  })
  clock2.advanceBy(14 * 60 * 1000)
  ctrl2.onUploadFinished(() => {
    procTimedOut = true
  })
  clock2.advanceBy(19 * 60 * 1000)
  assert.equal(procTimedOut, false)
  clock2.advanceBy(60 * 1000)
  assert.equal(procTimedOut, true)
})

test('来源校验：仅当 request_id 非空且与 X-Request-Id 响应头一致时认作 ZFrp 错误', () => {
  const valid = verifyZfrpErrorResponse({
    status: 422,
    contentType: 'application/json; charset=utf-8',
    requestIdHeader: 'req_abc',
    bodyText: JSON.stringify({
      error: { code: 'invalid_backup', message: '口令错误', request_id: 'req_abc' },
    }),
  })
  assert.equal(valid.verified, true)

  // 缺失 X-Request-Id 响应头（如代理伪造 JSON 401）
  assert.equal(
    verifyZfrpErrorResponse({
      status: 401,
      contentType: 'application/json',
      requestIdHeader: null,
      bodyText: JSON.stringify({
        error: { code: 'unauthorized', message: 'proxy', request_id: 'req_abc' },
      }),
    }).verified,
    false,
  )

  // request_id 与 X-Request-Id 不一致
  assert.equal(
    verifyZfrpErrorResponse({
      status: 401,
      contentType: 'application/json',
      requestIdHeader: 'req_1',
      bodyText: JSON.stringify({
        error: { code: 'unauthorized', message: 'proxy', request_id: 'req_2' },
      }),
    }).verified,
    false,
  )

  // HTML 代理错误页
  assert.equal(
    verifyZfrpErrorResponse({
      status: 503,
      contentType: 'text/html',
      requestIdHeader: 'req_proxy',
      bodyText: '<html>503 Service Unavailable</html>',
    }).verified,
    false,
  )
})

test('传完后未收到 202：取消、代理 503/408/HTML 502/无头 JSON 401、500 internal_error 一律为结果待确认', () => {
  // 传完前取消 -> 未改数据
  const beforeEnd = createUploadTracker()
  assert.equal(markUploadAborted(beforeEnd), 'aborted_before_upload_end')

  // 传完后取消 -> 结果待确认
  const afterEnd = createUploadTracker()
  markUploadFinished(afterEnd)
  assert.equal(markUploadAborted(afterEnd), 'outcome_uncertain')

  // 传完后断网
  const netErr = createUploadTracker()
  markUploadFinished(netErr)
  assert.equal(markUploadNetworkFailure(netErr), 'outcome_uncertain')

  // 传完后代理 HTML 503 / 408 / 502 / 无匹配请求头 JSON 401
  for (const res of [
    { status: 503, contentType: 'text/html', requestIdHeader: null, bodyText: '503' },
    { status: 408, contentType: 'text/html', requestIdHeader: 'req_gw', bodyText: '408' },
    { status: 502, contentType: 'text/html', requestIdHeader: null, bodyText: '<html>502</html>' },
    {
      status: 401,
      contentType: 'application/json',
      requestIdHeader: null,
      bodyText: JSON.stringify({ error: { code: 'unauthorized', message: 'auth' } }),
    },
  ]) {
    const t = createUploadTracker()
    markUploadFinished(t)
    assert.equal(resolveUploadHttpOutcome(t, res).stage, 'outcome_uncertain')
    assert.equal(t.has202, false)
  }

  // 可能发生在恢复发布后的 500 internal_error（即使来自 ZFrp）也归入待确认
  const postPublish500 = createUploadTracker()
  markUploadFinished(postPublish500)
  assert.equal(
    resolveUploadHttpOutcome(postPublish500, {
      status: 500,
      contentType: 'application/json',
      requestIdHeader: 'req_panic',
      bodyText: JSON.stringify({
        error: { code: 'internal_error', message: '服务器内部错误', request_id: 'req_panic' },
      }),
    }).stage,
    'outcome_uncertain',
  )

  // 可验证的 ZFrp 422 明确拒绝
  const verified422 = createUploadTracker()
  markUploadFinished(verified422)
  assert.equal(
    resolveUploadHttpOutcome(verified422, {
      status: 422,
      contentType: 'application/json',
      requestIdHeader: 'req_v1',
      bodyText: JSON.stringify({
        error: { code: 'invalid_backup', message: '口令错误', request_id: 'req_v1' },
      }),
    }).stage,
    'failed_definitive',
  )
})

test('未收到 202 且先断后通：无论探测到什么都只显示无法确认，不自动登出', () => {
  const state = createRecoveryEvaluator(false)

  const step1 = evaluateRecoveryStep(
    state,
    classifyReadyResponse({
      status: 502,
      contentType: 'text/html',
      requestIdHeader: null,
      bodyText: '<html>502</html>',
    }),
    null,
  )
  assert.equal(step1.outcome, 'polling')
  assert.equal(step1.shouldLogout, false)

  const step2 = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionRejected())
  assert.equal(step2.outcome, 'connected_unverified')
  assert.equal(step2.shouldLogout, false)
})

test('收到 202 后不依赖停机：可验证 ZFrp 401 即判定恢复生效并由用户手动去登录', () => {
  const state = createRecoveryEvaluator(true)

  // 即使没有捕捉到停机，只要 202 后 /readyz 连通且 /auth/me 返回带匹配 X-Request-Id 的 ZFrp 401 即判定成功
  const done = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionRejected())
  assert.equal(done.outcome, 'recovered')
  assert.equal(done.shouldLogout, false, 'must NOT auto-logout; user clicks to login')
})

test('收到 202 后先出现代理 502 且旧进程仍在（200）：继续探测，直到时限才提示可能未生效', () => {
  const state = createRecoveryEvaluator(true)

  // 一次代理 502：只算暂时连不上，继续探测
  const proxyDown = evaluateRecoveryStep(
    state,
    classifyReadyResponse({
      status: 502,
      contentType: 'text/html',
      requestIdHeader: null,
      bodyText: '502 Bad Gateway',
    }),
    null,
  )
  assert.equal(proxyDown.outcome, 'polling')

  // 旧进程仍在，返回 200：绝不提前下结论，继续探测
  const stillValid = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionValid())
  assert.equal(stillValid.outcome, 'polling')
  assert.equal(stillValid.shouldLogout, false)

  // 到达探测时限仍有效 -> 提示恢复可能未生效
  const timeoutRes = resolveRecoveryTimeout(state)
  assert.equal(timeoutRes.outcome, 'session_still_valid')
  assert.equal(timeoutRes.shouldLogout, false)

  // 手动继续探测时复用同一个 state，保留已有计数与观察结果
  const nextStep = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionRejected())
  assert.equal(state.totalAttempts, 3)
  assert.equal(state.sawUnreachable, true)
  assert.equal(state.sawValidSession, true)
  assert.equal(nextStep.outcome, 'recovered')
})

test('代理 JSON 401（缺头或头不匹配）与代理 502 不能被认作 ZFrp 401', () => {
  const proxyJson401NoHeader = classifyAuthMeResponse({
    status: 401,
    contentType: 'application/json',
    requestIdHeader: null,
    bodyText: JSON.stringify({ error: { code: 'unauthorized', message: 'proxy', request_id: 'r1' } }),
  })
  assert.equal(proxyJson401NoHeader, 'indeterminate')

  const proxyJson401Mismatch = classifyAuthMeResponse({
    status: 401,
    contentType: 'application/json',
    requestIdHeader: 'req_a',
    bodyText: JSON.stringify({ error: { code: 'unauthorized', message: 'proxy', request_id: 'req_b' } }),
  })
  assert.equal(proxyJson401Mismatch, 'indeterminate')

  const state = createRecoveryEvaluator(true)
  const step = evaluateRecoveryStep(state, zfrpReady(), proxyJson401NoHeader)
  assert.equal(step.outcome, 'polling')
  assert.equal(step.shouldLogout, false)
  assert.equal(state.sawProxyOrInvalidAuth, true)

  const timeoutRes = resolveRecoveryTimeout(state)
  assert.equal(timeoutRes.outcome, 'probe_auth_indeterminate')
  assert.equal(timeoutRes.shouldLogout, false)
})

test('unauthorizedGuard 支持多句柄与幂等释放', () => {
  assert.equal(isUnauthorizedRedirectSuspended(), false)
  const h1 = acquireUnauthorizedSuspension()
  const h2 = acquireUnauthorizedSuspension()
  assert.equal(isUnauthorizedRedirectSuspended(), true)
  assert.equal(h1.active, true)

  h1.release()
  h1.release()
  assert.equal(h1.active, false)
  assert.equal(isUnauthorizedRedirectSuspended(), true)

  h2.release()
  assert.equal(isUnauthorizedRedirectSuspended(), false)
})
