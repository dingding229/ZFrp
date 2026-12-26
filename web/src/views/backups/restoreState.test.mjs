import test from 'node:test'
import assert from 'node:assert/strict'
import {
  classifyAuthMeResponse,
  classifyReadyResponse,
  createRecoveryEvaluator,
  createUploadTracker,
  evaluateRecoveryStep,
  markUploadAborted,
  markUploadFinished,
  markUploadHttpResponse,
  markUploadNetworkFailure,
  resolveRecoveryTimeout,
  RESTORE_UPLOAD_TIMEOUT_MS,
} from './restoreState.ts'

function zfrpReady() {
  return classifyReadyResponse({
    status: 200,
    contentType: 'application/json; charset=utf-8',
    bodyText: JSON.stringify({ status: 'ready' }),
  })
}

function zfrpNotReady() {
  return classifyReadyResponse({
    status: 503,
    contentType: 'application/json',
    bodyText: JSON.stringify({ error: { code: 'not_ready', message: '服务尚未就绪' } }),
  })
}

function zfrpSessionRejected() {
  return classifyAuthMeResponse({
    status: 401,
    contentType: 'application/json',
    bodyText: JSON.stringify({ error: { code: 'unauthorized', message: '请先登录', request_id: 'r1' } }),
  })
}

function zfrpSessionValid() {
  return classifyAuthMeResponse({
    status: 200,
    contentType: 'application/json',
    bodyText: JSON.stringify({ username: 'admin', totp_enabled: true }),
  })
}

test('超时设置覆盖服务端 15 分钟上传窗口与后续校验时间', () => {
  assert.ok(RESTORE_UPLOAD_TIMEOUT_MS > 15 * 60 * 1000)
})

test('传完前取消标记为未改数据；传完后未收到 202 时取消标记为结果待确认', () => {
  const beforeEnd = createUploadTracker()
  assert.equal(markUploadAborted(beforeEnd), 'aborted_before_upload_end')
  assert.equal(beforeEnd.has202, false)

  const afterEnd = createUploadTracker()
  markUploadFinished(afterEnd)
  assert.equal(afterEnd.stage, 'awaiting_server')
  assert.equal(markUploadAborted(afterEnd), 'outcome_uncertain')
  assert.equal(afterEnd.has202, false)

  const netErr = createUploadTracker()
  markUploadFinished(netErr)
  assert.equal(markUploadNetworkFailure(netErr), 'outcome_uncertain')

  const proxy502 = createUploadTracker()
  markUploadFinished(proxy502)
  assert.equal(markUploadHttpResponse(proxy502, 502), 'outcome_uncertain')
  assert.equal(proxy502.has202, false)
})

test('未收到 202 且先断后通：绝不宣告恢复成功、不自动登出', () => {
  const state = createRecoveryEvaluator(false)

  // 先遇到 502 或断网
  const step1 = evaluateRecoveryStep(
    state,
    classifyReadyResponse({ status: 502, contentType: 'text/html', bodyText: '<html>502</html>' }),
    null,
  )
  assert.equal(step1.outcome, 'polling')
  assert.equal(step1.shouldLogout, false)

  // 随后 ZFrp 面板重新连通，即便会话为 401 也只能提示已连通但无法确认恢复是否执行
  const step2 = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionRejected())
  assert.equal(step2.outcome, 'connected_unverified')
  assert.equal(step2.shouldLogout, false)
})

test('收到 202 后看到服务重启且旧会话被 ZFrp 401 拒绝：才判定已恢复并登出', () => {
  const state = createRecoveryEvaluator(true)

  // 第一次尚未重启（旧进程仍响应 200），继续等待，不可提前下结论
  const stillOld = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionValid())
  assert.equal(stillOld.outcome, 'polling')
  assert.equal(stillOld.shouldLogout, false)

  // 观察到重启停机窗口
  const down = evaluateRecoveryStep(state, zfrpNotReady(), null)
  assert.equal(down.outcome, 'polling')
  assert.equal(state.sawDowntime, true)

  // 重启后 /readyz 恢复，且 /auth/me 返回 ZFrp 自己的 401 JSON
  const done = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionRejected())
  assert.equal(done.outcome, 'recovered')
  assert.equal(done.shouldLogout, true)
})

test('收到 202 后服务已重启但旧会话仍有效：提示恢复可能未生效且不登出', () => {
  const state = createRecoveryEvaluator(true)

  evaluateRecoveryStep(state, classifyReadyResponse({ networkError: true }), null)
  const step2 = evaluateRecoveryStep(state, zfrpReady(), zfrpSessionValid())

  assert.equal(step2.outcome, 'session_still_valid')
  assert.equal(step2.shouldLogout, false)
})

test('代理返回的 401 或 502 不能被当作服务已恢复或旧会话失效的证据', () => {
  const proxy401 = classifyAuthMeResponse({
    status: 401,
    contentType: 'text/html',
    bodyText: '<html>401 Authorization Required</html>',
  })
  assert.equal(proxy401, 'indeterminate')

  const proxy401JsonWrongShape = classifyAuthMeResponse({
    status: 401,
    contentType: 'application/json',
    bodyText: JSON.stringify({ message: 'proxy auth required' }),
  })
  assert.equal(proxy401JsonWrongShape, 'indeterminate')

  const proxy502Ready = classifyReadyResponse({
    status: 502,
    contentType: 'text/html',
    bodyText: '<html>502 Bad Gateway</html>',
  })
  assert.equal(proxy502Ready, 'proxy_or_down')

  const state = createRecoveryEvaluator(true)
  // 代理 502 记为不可达，但绝不判定已恢复
  assert.equal(evaluateRecoveryStep(state, proxy502Ready, null).outcome, 'polling')
  // 面板 ready 后若 /auth/me 返回代理 401 或代理 502，不能判定 recovered
  const afterProxy401 = evaluateRecoveryStep(state, zfrpReady(), proxy401)
  assert.equal(afterProxy401.outcome, 'polling')
  assert.equal(afterProxy401.shouldLogout, false)

  const proxy502Auth = classifyAuthMeResponse({
    status: 502,
    contentType: 'text/html',
    bodyText: '502 Bad Gateway',
  })
  const afterProxy502 = evaluateRecoveryStep(state, zfrpReady(), proxy502Auth)
  assert.equal(afterProxy502.outcome, 'polling')
  assert.equal(afterProxy502.shouldLogout, false)

  // 超时也不得误报恢复成功
  const timeoutEval = resolveRecoveryTimeout(state)
  assert.equal(timeoutEval.outcome, 'restart_auth_indeterminate')
  assert.equal(timeoutEval.shouldLogout, false)
})

test('未收到 202 超时返回 uncertain_timeout，而非已提交成功', () => {
  const state = createRecoveryEvaluator(false)
  evaluateRecoveryStep(state, classifyReadyResponse({ networkError: true }), null)
  const timeoutEval = resolveRecoveryTimeout(state)
  assert.equal(timeoutEval.outcome, 'uncertain_timeout')
  assert.equal(timeoutEval.shouldLogout, false)
})
