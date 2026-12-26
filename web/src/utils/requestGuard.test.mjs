import assert from 'node:assert/strict'
import test from 'node:test'
import {
  createCoalescedScheduler,
  createStaleResource,
  createVersionedChannel,
} from './requestGuard.ts'
import {
  resetDynamicImportFailuresForTest,
  retryableDynamicImport,
} from './retryDynamicImport.ts'
import { sanitizeRedirect } from './redirect.ts'
import {
  getActiveLeaveGuardMessage,
  getImportSessionStatus,
  hasActiveUnsavedDraft,
  registerImportStatusProvider,
  registerUnsavedDraftChecker,
} from './draftGuard.ts'

test('总览独立数据源序号校验：旧响应晚于新响应返回时不得覆盖新告警计数', async () => {
  const overviewChannel = createVersionedChannel()
  const systemInfoChannel = createVersionedChannel()

  let alertsActive = 0
  let sysVersion = ''

  async function fetchOverview(delayMs, alertsValue) {
    const token = overviewChannel.begin()
    await new Promise((r) => setTimeout(r, delayMs))
    if (!overviewChannel.isCurrent(token)) return
    alertsActive = alertsValue
  }

  async function fetchSystemInfo(delayMs, versionValue) {
    const token = systemInfoChannel.begin()
    await new Promise((r) => setTimeout(r, delayMs))
    if (!systemInfoChannel.isCurrent(token)) return
    sysVersion = versionValue
  }

  // 请求 1（慢，0 条告警）先发出，请求 2（快，2 条告警）后发出；systemInfo 独立不互废
  const pOld = fetchOverview(40, 0)
  const pSys = fetchSystemInfo(10, '1.2.3')
  const pNew = fetchOverview(10, 2)

  await Promise.all([pOld, pSys, pNew])

  assert.equal(alertsActive, 2)
  assert.equal(sysVersion, '1.2.3')
})

test('服务端页并行加载：单刷新 frps 不得作废仍在途的 nodes 响应', async () => {
  const frpsChannel = createVersionedChannel()
  const nodesChannel = createVersionedChannel()

  let frpsItems = []
  let nodes = []

  async function loadFrpsOnly(delayMs, label) {
    const token = frpsChannel.begin()
    await new Promise((r) => setTimeout(r, delayMs))
    if (!frpsChannel.isCurrent(token)) return
    frpsItems = [label]
  }

  async function loadNodesOnly(delayMs, online) {
    const token = nodesChannel.begin()
    await new Promise((r) => setTimeout(r, delayMs))
    if (!nodesChannel.isCurrent(token)) return
    nodes = [{ id: 'nod_1', online }]
  }

  const allPromise = Promise.all([loadFrpsOnly(30, 'old-frps'), loadNodesOnly(35, true)])
  const midEventPromise = loadFrpsOnly(10, 'new-frps')

  await Promise.all([allPromise, midEventPromise])

  assert.deepEqual(frpsItems, ['new-frps'])
  assert.deepEqual(nodes, [{ id: 'nod_1', online: true }])
})

test('设备页：刷新失败保留 stale 标记；从注册码页切到未记录实例先刷新过期设备再查实例', async () => {
  const staleStates = []
  const nodesRes = createStaleResource()
  const orphansRes = createStaleResource((s) => staleStates.push(s))

  let currentNodes = ['nod_old']
  const queriedOrphanNodes = []
  let failNodesNext = false

  async function loadNodes() {
    const attempt = nodesRes.begin()
    await new Promise((r) => setTimeout(r, 5))
    if (failNodesNext) {
      attempt.markFailed()
      return false
    }
    if (!attempt.markSucceeded()) return false
    currentNodes = ['nod_new_1', 'nod_new_2']
    return true
  }

  async function refreshOrphansWithFreshNodes() {
    if (orphansRes.isDisposed()) return
    let ok = true
    if (nodesRes.needsRefresh()) {
      ok = await loadNodes()
      if (orphansRes.isDisposed()) return
    }
    if (!ok) {
      orphansRes.markStale()
      return
    }
    const attempt = orphansRes.begin()
    queriedOrphanNodes.push(...currentNodes)
    attempt.markSucceeded()
  }

  // 1) 在注册码页收到 node.changed：标脏但不立即扫描
  nodesRes.markStale()
  orphansRes.markStale()
  assert.equal(nodesRes.isStale(), true)
  assert.equal(orphansRes.isStale(), true)

  // 2) 若刷新 nodes 失败：保留 stale 且不查询 orphans
  failNodesNext = true
  await refreshOrphansWithFreshNodes()
  assert.equal(nodesRes.isStale(), true)
  assert.equal(orphansRes.isStale(), true)
  assert.deepEqual(queriedOrphanNodes, [])

  // 3) 恢复后切到“未记录的实例”：先刷新设备再查新设备列表
  failNodesNext = false
  await refreshOrphansWithFreshNodes()
  assert.equal(nodesRes.isStale(), false)
  assert.equal(orphansRes.isStale(), false)
  assert.deepEqual(queriedOrphanNodes, ['nod_new_1', 'nod_new_2'])
  assert.equal(staleStates.at(-1), false)
})

test('请求进行中再次收到脏事件时，旧请求成功后仍保持 stale', async () => {
  const res = createStaleResource()
  res.markStale()
  const attempt = res.begin()
  // 请求期间新事件到达
  res.markStale()
  attempt.markSucceeded()
  assert.equal(res.isStale(), true)
  assert.equal(res.needsRefresh(), true)
})

test('离开页面 dispose 后：在途前置请求完成不再启动后续查询，也不写入状态', async () => {
  const nodesRes = createStaleResource()
  const orphansRes = createStaleResource()
  let orphanCalls = 0
  let wroteNodes = false

  async function runSequenceAndLeaveMidway() {
    const attempt = nodesRes.begin()
    await new Promise((r) => setTimeout(r, 15))
    if (!attempt.markSucceeded()) return
    wroteNodes = true
    if (!orphansRes.isDisposed()) {
      orphanCalls += 1
    }
  }

  const p = runSequenceAndLeaveMidway()
  nodesRes.dispose()
  orphansRes.dispose()
  await p

  assert.equal(wroteNodes, false)
  assert.equal(orphanCalls, 0)
  assert.equal(nodesRes.needsRefresh(), false)
})

test('隧道详情与访问端：请求合并器销毁后不再触发回调', async () => {
  let flushed = 0
  const scheduler = createCoalescedScheduler(() => {
    flushed += 1
  }, { debounceMs: 20, maxWaitMs: 60 })

  scheduler.schedule('tunnel.changed')
  scheduler.dispose()
  await new Promise((r) => setTimeout(r, 40))
  assert.equal(flushed, 0)
})

test('动态导入 404 失败后重试使用递增查询参数绕过 ES 模块缓存并在成功后复位', async () => {
  resetDynamicImportFailuresForTest()
  const urls = []
  let attempts = 0

  await assert.rejects(
    retryableDynamicImport(
      async () => {
        attempts += 1
        throw new Error('404 Not Found')
      },
      './CreateBackupModal-abc.js',
      'https://panel.local/assets/BackupsView-123.js',
    ),
  )
  assert.equal(attempts, 1)

  // 第二次仍失败 -> 追加 _zfrp_retry=1，失败后计数升到 2
  await assert.rejects(
    retryableDynamicImport(
      async () => ({ default: 'unexpected' }),
      './CreateBackupModal-abc.js',
      'https://panel.local/assets/BackupsView-123.js',
      async (u) => {
        urls.push(u)
        throw new Error('still 404')
      },
    ),
  )

  // 第三次恢复成功 -> 追加 _zfrp_retry=2，并清除失败记录
  const loaded = await retryableDynamicImport(
    async () => ({ default: 'unexpected' }),
    './CreateBackupModal-abc.js',
    'https://panel.local/assets/BackupsView-123.js',
    async (u) => {
      urls.push(u)
      return { default: 'ok' }
    },
  )
  assert.deepEqual(loaded, { default: 'ok' })
  assert.deepEqual(urls, [
    'https://panel.local/assets/CreateBackupModal-abc.js?_zfrp_retry=1',
    'https://panel.local/assets/CreateBackupModal-abc.js?_zfrp_retry=2',
  ])

  // 成功后下一次走回原生 primary
  const again = await retryableDynamicImport(
    async () => ({ default: 'primary-ok' }),
    './CreateBackupModal-abc.js',
    'https://panel.local/assets/BackupsView-123.js',
  )
  assert.deepEqual(again, { default: 'primary-ok' })
})

test('sanitizeRedirect：允许站内相对路径并拒绝协议相对及外部跳转', () => {
  assert.equal(sanitizeRedirect('/devices?tab=orphans#top'), '/devices?tab=orphans#top')
  assert.equal(sanitizeRedirect('  /frps/123  '), '/frps/123')
  assert.equal(sanitizeRedirect('//evil.example/phish'), '/')
  assert.equal(sanitizeRedirect('/\\evil.example/phish'), '/')
  assert.equal(sanitizeRedirect('https://evil.example/login'), '/')
  assert.equal(sanitizeRedirect('javascript:alert(1)'), '/')
  assert.equal(sanitizeRedirect(''), '/')
  assert.equal(sanitizeRedirect(null), '/')
})

test('draftGuard：导入会话状态优先级与主动退出离开提醒仅在内存协同', () => {
  assert.equal(getImportSessionStatus(), 'none')
  assert.equal(hasActiveUnsavedDraft(), false)
  assert.equal(getActiveLeaveGuardMessage(), null)

  const unregDraft = registerImportStatusProvider(() => 'draft')
  const unregSub = registerImportStatusProvider(() => 'submitting')
  assert.equal(getImportSessionStatus(), 'submitting')
  assert.equal(hasActiveUnsavedDraft(), true)
  assert.match(getActiveLeaveGuardMessage() || '', /正在提交中/)

  unregSub()
  assert.equal(getImportSessionStatus(), 'draft')
  assert.match(getActiveLeaveGuardMessage() || '', /未提交的配置/)

  const unregUncertain = registerImportStatusProvider(() => 'uncertain')
  assert.equal(getImportSessionStatus(), 'uncertain')
  assert.match(getActiveLeaveGuardMessage() || '', /尚待确认/)

  unregUncertain()
  unregDraft()
  assert.equal(getImportSessionStatus(), 'none')
  assert.equal(hasActiveUnsavedDraft(), false)
  assert.equal(getActiveLeaveGuardMessage(), null)

  const unregOtherDraft = registerUnsavedDraftChecker(() => true)
  assert.equal(getImportSessionStatus(), 'none')
  assert.equal(hasActiveUnsavedDraft(), true)
  assert.match(getActiveLeaveGuardMessage() || '', /未提交的配置内容/)
  unregOtherDraft()
  assert.equal(hasActiveUnsavedDraft(), false)
  assert.equal(getActiveLeaveGuardMessage(), null)
})
