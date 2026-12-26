import assert from 'node:assert/strict'
import crypto from 'node:crypto'
import fs from 'node:fs'
import http from 'node:http'
import { createRequire } from 'node:module'
import path from 'node:path'

const requireFrom = process.env.PW_DIR
  ? path.join(process.env.PW_DIR, 'package.json')
  : import.meta.url
const { chromium } = createRequire(requireFrom)('playwright-core')

const distDir = path.resolve(process.env.DIST_DIR || path.resolve(process.cwd(), '../../dist'))

const MIME_TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
}

function json(res, status, data, reqId = `req_${Date.now()}`) {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'X-Request-Id': reqId,
    'Cache-Control': 'no-store',
  })
  res.end(JSON.stringify(data))
}

function encodeWsFrame(opcode, payloadBuffer) {
  const len = payloadBuffer.length
  let header
  if (len < 126) {
    header = Buffer.from([0x80 | opcode, len])
  } else if (len < 65536) {
    header = Buffer.alloc(4)
    header[0] = 0x80 | opcode
    header[1] = 126
    header.writeUInt16BE(len, 2)
  } else {
    header = Buffer.alloc(10)
    header[0] = 0x80 | opcode
    header[1] = 127
    header.writeBigUInt64BE(BigInt(len), 2)
  }
  return Buffer.concat([header, payloadBuffer])
}

function sendWsJson(socket, obj) {
  if (!socket || socket.destroyed) return
  socket.write(encodeWsFrame(0x1, Buffer.from(JSON.stringify(obj), 'utf8')))
}

function closeWsWithCode(socket, code, reason = '') {
  if (!socket || socket.destroyed) return
  const reasonBuf = Buffer.from(reason, 'utf8')
  const payload = Buffer.alloc(2 + reasonBuf.length)
  payload.writeUInt16BE(code, 0)
  reasonBuf.copy(payload, 2)
  socket.write(encodeWsFrame(0x8, payload))
  socket.end()
}

function parseClientFrames(socket, onMessage) {
  let buf = Buffer.alloc(0)
  socket.on('data', (chunk) => {
    buf = Buffer.concat([buf, chunk])
    while (buf.length >= 2) {
      const b0 = buf[0]
      const b1 = buf[1]
      const opcode = b0 & 0x0f
      const masked = (b1 & 0x80) !== 0
      let len = b1 & 0x7f
      let offset = 2
      if (len === 126) {
        if (buf.length < 4) return
        len = buf.readUInt16BE(2)
        offset = 4
      } else if (len === 127) {
        if (buf.length < 10) return
        len = Number(buf.readBigUInt64BE(2))
        offset = 10
      }
      const maskLen = masked ? 4 : 0
      if (buf.length < offset + maskLen + len) return
      let payload = Buffer.from(buf.subarray(offset + maskLen, offset + maskLen + len))
      if (masked) {
        const mask = buf.subarray(offset, offset + 4)
        for (let i = 0; i < payload.length; i += 1) {
          payload[i] ^= mask[i % 4]
        }
      }
      buf = buf.subarray(offset + maskLen + len)
      if (opcode === 0x8) {
        socket.end()
        return
      }
      if (opcode === 0x9) {
        socket.write(encodeWsFrame(0xa, payload))
        continue
      }
      if (opcode === 0x1) {
        try {
          onMessage(JSON.parse(payload.toString('utf8')))
        } catch {
          // ignore
        }
      }
    }
  })
}

function startHarnessServer() {
  const now = new Date().toISOString()
  const sockets = new Set()
  const subscribedTopics = new Set()
  const state = {
    mode: 'default',
    // Overview
    overviewCallCount: 0,
    releaseSlowOverview: null,
    slowOverviewCompleted: false,
    // Frps
    frpsVersion: 1,
    releaseSlowFrpsNodes: null,
    slowFrpsNodesDone: false,
    // Devices
    nodesCallCount: 0,
    nodesFail: false,
    nodesPage2Fail: false,
    nodesTotal: 1,
    orphanQueries: [],
    orphanHangNext: false,
    releaseSlowOrphan: null,
    slowOrphanFinished: false,
    // Auth
    authMe503: false,
    logoutCalls: 0,
    // Tunnels
    visitorsList: [],
    visitorsCallCount: 0,
    // Import
    confirmHang: false,
  }

  function makeNode(id, name, online = true) {
    return {
      id,
      name,
      role: 'hybrid',
      remark: '',
      hostname: name,
      os: 'linux',
      arch: 'amd64',
      agent_version: '0.1.0',
      capabilities: [],
      online,
      credential_status: 'active',
      last_ip: '203.0.113.10',
      last_seen_at: now,
      created_at: now,
    }
  }

  const server = http.createServer(async (req, res) => {
    const rawUrl = req.url || '/'
    const qIdx = rawUrl.indexOf('?')
    const p = qIdx >= 0 ? rawUrl.slice(0, qIdx) : rawUrl
    const search = qIdx >= 0 ? new URLSearchParams(rawUrl.slice(qIdx + 1)) : new URLSearchParams()

    if (p === '/api/v1/auth/setup') return json(res, 200, { initialized: true })
    if (p === '/api/v1/auth/me') {
      if (state.authMe503) {
        return json(res, 503, { error: { code: 'not_ready', message: 'auth probe unavailable' } })
      }
      return json(res, 200, { username: 'admin', totp_enabled: false, session_expires_at: now })
    }
    if (p === '/api/v1/auth/logout' && req.method === 'POST') {
      state.logoutCalls += 1
      return json(res, 200, {})
    }

    if (p === '/api/v1/overview') {
      state.overviewCallCount += 1
      const callIdx = state.overviewCallCount
      if (state.mode === 'overview_oor' && callIdx === 1) {
        res.writeHead(200, {
          'Content-Type': 'application/json; charset=utf-8',
          'Cache-Control': 'no-store',
        })
        res.flushHeaders()
        await new Promise((resolve) => {
          state.releaseSlowOverview = resolve
        })
        state.slowOverviewCompleted = true
        return res.end(
          JSON.stringify({
            nodes: { total: 1, online: 1 },
            frps: { total: 1, running: 1, failed: 0 },
            frpc: { total: 1, running: 1, failed: 0 },
            tunnels: { total: 1, enabled: 1, running: 1, error: 0 },
            traffic_today: { bytes_in: 100, bytes_out: 200 },
            firing_alerts: 0,
            recent_events: [],
          }),
        )
      }
      return json(res, 200, {
        nodes: { total: 1, online: 1 },
        frps: { total: 1, running: 1, failed: 0 },
        frpc: { total: 1, running: 1, failed: 0 },
        tunnels: { total: 1, enabled: 1, running: 1, error: 0 },
        traffic_today: { bytes_in: 100, bytes_out: 200 },
        firing_alerts: state.mode === 'overview_oor' ? 2 : 0,
        recent_events: [],
      })
    }

    if (p === '/api/v1/system/info') {
      return json(res, 200, {
        version: '0.1.0-test',
        commit: 'testrev',
        frp_baseline_version: '0.62.0',
        schema_version: 1,
        agent_protocol: { min: 1, max: 1 },
        started_at: now,
      })
    }

    if (p === '/api/v1/nodes') {
      state.nodesCallCount += 1
      const page = Number(search.get('page') || '1')

      if (state.mode === 'frps_single_refresh' && state.nodesCallCount === 1) {
        await new Promise((resolve) => {
          state.releaseSlowFrpsNodes = resolve
        })
        state.slowFrpsNodesDone = true
        return json(res, 200, {
          items: [makeNode('nod_hk', 'hk-node-01', true)],
          page: 1,
          page_size: 100,
          total: 1,
        })
      }

      if (state.mode === 'devices_scope') {
        if (state.nodesFail || (page === 2 && state.nodesPage2Fail)) {
          return json(res, 500, { error: { code: 'internal_error', message: 'mock nodes failure' } })
        }
        return json(res, 200, {
          items: [makeNode('nod_p1_1', 'edge-page1-01', true)],
          page,
          page_size: Number(search.get('page_size') || '20'),
          total: state.nodesTotal,
        })
      }

      return json(res, 200, {
        items: [makeNode('nod_hk', 'hk-node-01', true)],
        page: 1,
        page_size: 100,
        total: 1,
      })
    }

    if (p.startsWith('/api/v1/nodes/') && p.endsWith('/orphans')) {
      const id = p.slice('/api/v1/nodes/'.length, -'/orphans'.length)
      state.orphanQueries.push(id)
      if (state.orphanHangNext) {
        state.orphanHangNext = false
        await new Promise((resolve) => {
          state.releaseSlowOrphan = resolve
        })
        state.slowOrphanFinished = true
        return json(res, 200, {
          items: [
            {
              instance_id: 'orphan-stale-01',
              name: 'orphan-stale-01',
              kind: 'frpc',
              config_path: '/etc/frp/frpc.toml',
              pid: 4242,
              detected_at: now,
            },
          ],
        })
      }
      return json(res, 200, { items: [] })
    }

    if (p === '/api/v1/frps') {
      if (state.mode === 'frps_single_refresh') {
        const name = state.frpsVersion >= 2 ? 'hk-frps-updated' : 'hk-frps-initial'
        return json(res, 200, {
          items: [
            {
              id: 'frps_1',
              node_id: 'nod_hk',
              name,
              public_host: 'hk.example.com',
              bind_addr: '0.0.0.0',
              bind_port: 7000,
              vhost_http_port: 0,
              vhost_https_port: 0,
              tcpmux_connect_port: 0,
              subdomain_host: '',
              allow_ports: [],
              options: {},
              instance: {
                id: 'frps_1',
                node_id: 'nod_hk',
                node_name: 'hk-node-01',
                kind: 'frps',
                name,
                desired_state: 'running',
                state: 'running',
                version: '0.62.0',
                config_revision: 1,
                applied_revision: 1,
                last_error: '',
                created_at: now,
                updated_at: now,
              },
              sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
              created_at: now,
              updated_at: now,
            },
          ],
        })
      }
      return json(res, 200, {
        items: [
          {
            id: 'frps_1',
            node_id: 'nod_hk',
            name: 'hk-frps-01',
            public_host: 'hk.example.com',
            bind_addr: '0.0.0.0',
            bind_port: 7000,
            vhost_http_port: 0,
            vhost_https_port: 0,
            tcpmux_connect_port: 0,
            subdomain_host: '',
            allow_ports: [],
            options: {},
            instance: {
              id: 'frps_1',
              node_id: 'nod_hk',
              node_name: 'hk-node-01',
              kind: 'frps',
              name: 'hk-frps-01',
              desired_state: 'running',
              state: 'running',
              version: '0.62.0',
              config_revision: 1,
              applied_revision: 1,
              last_error: '',
              created_at: now,
              updated_at: now,
            },
            sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
            created_at: now,
            updated_at: now,
          },
        ],
      })
    }

    if (p === '/api/v1/frpc') {
      return json(res, 200, {
        items: [
          {
            id: 'frpc_1',
            node_id: 'nod_hk',
            frps_id: 'frps_1',
            name: 'edge-frpc-01',
            options: {},
            instance: {
              id: 'frpc_1',
              node_id: 'nod_hk',
              node_name: 'hk-node-01',
              kind: 'frpc',
              name: 'edge-frpc-01',
              desired_state: 'running',
              state: 'running',
              version: '0.62.0',
              config_revision: 1,
              applied_revision: 1,
              last_error: '',
              created_at: now,
              updated_at: now,
            },
            sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
            created_at: now,
            updated_at: now,
          },
        ],
      })
    }

    if (p === '/api/v1/tunnels') {
      return json(res, 200, {
        items: [
          {
            id: 'tun_stcp_1',
            frpc_id: 'frpc_1',
            node_id: 'nod_hk',
            node_name: 'hk-node-01',
            frps_id: 'frps_1',
            name: 'priv-ssh-stcp',
            type: 'stcp',
            enabled: true,
            local_ip: '127.0.0.1',
            local_port: 22,
            remote_port: 0,
            custom_domains: [],
            subdomain: '',
            locations: [],
            secret_name: '',
            secrets_set: ['secret_key'],
            header_names: { request_headers: [], response_headers: [], plugin_request_headers: [] },
            remark: '',
            status: 'running',
            sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
            last_error: '',
            created_at: now,
            updated_at: now,
          },
        ],
        page: 1,
        page_size: 20,
        total: 1,
      })
    }

    if (p === '/api/v1/visitors') {
      state.visitorsCallCount += 1
      return json(res, 200, { items: state.visitorsList })
    }

    if (p === '/api/v1/config-import/preview') {
      return json(res, 200, {
        kind: 'frps',
        format: 'toml',
        instance: { fields: { name: 'imp-frps', bind_port: 7000, public_host: 'imp.example.com' } },
        tunnels: [],
        issues: [],
        can_confirm: true,
      })
    }

    if (p === '/api/v1/config-import/confirm') {
      if (state.confirmHang) {
        await new Promise((resolve) => setTimeout(resolve, 60000))
      }
      return json(res, 500, { error: { code: 'internal_error', message: 'mock confirm error' } })
    }

    if (p.startsWith('/api/')) {
      if (p === '/api/v1/enrollments' || p === '/api/v1/alert-events') {
        return json(res, 200, { items: [], page: 1, page_size: 20, total: 0 })
      }
      return json(res, 200, { items: [] })
    }

    let filePath = path.join(distDir, p === '/' ? 'index.html' : p)
    if (!filePath.startsWith(distDir) || !fs.existsSync(filePath) || fs.statSync(filePath).isDirectory()) {
      filePath = path.join(distDir, 'index.html')
    }
    const ext = path.extname(filePath)
    res.writeHead(200, { 'Content-Type': MIME_TYPES[ext] || 'application/octet-stream' })
    fs.createReadStream(filePath).pipe(res)
  })

  server.on('upgrade', (req, socket) => {
    const key = req.headers['sec-websocket-key']
    if (!key) {
      socket.destroy()
      return
    }
    const accept = crypto
      .createHash('sha1')
      .update(`${key}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`)
      .digest('base64')
    socket.write(
      [
        'HTTP/1.1 101 Switching Protocols',
        'Upgrade: websocket',
        'Connection: Upgrade',
        `Sec-WebSocket-Accept: ${accept}`,
        '',
        '',
      ].join('\r\n'),
    )
    sockets.add(socket)
    socket.on('close', () => sockets.delete(socket))
    sendWsJson(socket, { type: 'ready' })
    parseClientFrames(socket, (msg) => {
      if (msg?.type === 'subscribe' && Array.isArray(msg.topics)) {
        for (const topic of msg.topics) {
          subscribedTopics.add(topic)
          sendWsJson(socket, { type: 'subscribed', topic, request_id: msg.request_id || '' })
        }
      }
    })
  })

  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address()
      resolve({
        server,
        state,
        baseUrl: `http://127.0.0.1:${addr.port}`,
        resetWsState() {
          subscribedTopics.clear()
        },
        async waitForWsConnected() {
          const deadline = Date.now() + 8000
          while (sockets.size === 0) {
            if (Date.now() > deadline) throw new Error('timed out waiting for websocket client')
            await new Promise((r) => setTimeout(r, 20))
          }
        },
        async waitForTopicSubscribed(topic) {
          const deadline = Date.now() + 8000
          while (sockets.size === 0 || !subscribedTopics.has(topic)) {
            if (Date.now() > deadline) {
              throw new Error(`timed out waiting for ws topic subscription: ${topic}`)
            }
            await new Promise((r) => setTimeout(r, 20))
          }
        },
        pushWsEvent(topic, entityId = 'ent_1') {
          const msg = {
            type: 'event',
            topic,
            entity_id: entityId,
            at: new Date().toISOString(),
            data: {},
          }
          for (const sock of sockets) sendWsJson(sock, msg)
        },
        closeAllWs(code, reason = '') {
          for (const sock of [...sockets]) closeWsWithCode(sock, code, reason)
        },
      })
    })
  })
}

const {
  server,
  state,
  baseUrl,
  resetWsState,
  waitForWsConnected,
  waitForTopicSubscribed,
  pushWsEvent,
  closeAllWs,
} = await startHarnessServer()
const browser = await chromium.launch({ headless: true })

try {
  // 1) Overview 乱序响应不回跳（旧 0 告警响应晚到，新 2 告警不被覆盖）
  {
    resetWsState()
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'overview_oor'
    state.overviewCallCount = 0
    state.releaseSlowOverview = null
    state.slowOverviewCompleted = false

    await page.goto(`${baseUrl}/`, { waitUntil: 'domcontentloaded' })
    const startWait = Date.now()
    while (state.overviewCallCount < 1 || !state.releaseSlowOverview) {
      if (Date.now() - startWait > 5000) throw new Error('overview call #1 did not arrive')
      await new Promise((r) => setTimeout(r, 20))
    }
    await waitForTopicSubscribed('alert.changed')

    // 通过实时事件触发第 2 次快 /overview（返回 firing_alerts: 2）
    pushWsEvent('alert.changed', 'alt_1')
    const alertCard = page.locator('.metric-card').filter({ hasText: '活动告警' })
    try {
      await alertCard.waitFor({ state: 'visible', timeout: 8000 })
    } catch (e) {
      const diag = await page.evaluate(() => ({
        url: location.href,
        text: document.body.innerText.slice(0, 400),
      }))
      throw new Error(`Case1 wait failed: calls=${state.overviewCallCount} diag=${JSON.stringify(diag)}: ${e.message}`)
    }
    await alertCard.locator('.metric-value .mono').filter({ hasText: '2' }).waitFor({ state: 'visible', timeout: 8000 })
    assert.match(await alertCard.textContent(), /2\s*条告警中/)

    // 放行第 1 次慢 /overview（返回 firing_alerts: 0）
    state.releaseSlowOverview()
    const waitSlow = Date.now()
    while (!state.slowOverviewCompleted) {
      if (Date.now() - waitSlow > 5000) throw new Error('slow overview did not complete')
      await new Promise((r) => setTimeout(r, 20))
    }
    await new Promise((r) => setTimeout(r, 80))
    assert.match(await alertCard.textContent(), /2\s*条告警中/, 'stale slow overview must not roll back alerts count')
    await ctx.close()
    console.log('✓ Case 1: Overview out-of-order responses did not roll back alert count')
  }

  // 2) Frps 单刷新保留在途 /nodes（不会把在线节点作废成空白/未知）
  {
    resetWsState()
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'frps_single_refresh'
    state.frpsVersion = 1
    state.nodesCallCount = 0
    state.releaseSlowFrpsNodes = null
    state.slowFrpsNodesDone = false

    await page.goto(`${baseUrl}/frps`, { waitUntil: 'domcontentloaded' })
    const t0 = Date.now()
    while (!state.releaseSlowFrpsNodes) {
      if (Date.now() - t0 > 5000) throw new Error('frps nodes slow call did not start')
      await new Promise((r) => setTimeout(r, 20))
    }
    await page.getByText('hk-frps-initial').waitFor({ state: 'visible', timeout: 8000 })
    await waitForTopicSubscribed('instance.changed')

    // 在 /nodes 仍在途时收到 instance.changed：仅单刷 /frps
    state.frpsVersion = 2
    pushWsEvent('instance.changed', 'frps_1')
    await page.getByText('hk-frps-updated').waitFor({ state: 'visible', timeout: 8000 })

    // 放行第 1 次在途 /nodes，节点名称与在线徽章必须被保留
    state.releaseSlowFrpsNodes()
    const t1 = Date.now()
    while (!state.slowFrpsNodesDone) {
      if (Date.now() - t1 > 5000) throw new Error('slow frps nodes did not finish')
      await new Promise((r) => setTimeout(r, 20))
    }
    await new Promise((r) => setTimeout(r, 80))
    await page.getByText('hk-node-01').waitFor({ state: 'visible', timeout: 5000 })
    const row = page.locator('tr').filter({ hasText: 'hk-frps-updated' }).first()
    assert.match(await row.textContent(), /在线/, 'in-flight /nodes response must be preserved after single /frps refresh')
    await ctx.close()
    console.log('✓ Case 2: Frps single refresh preserved in-flight /nodes response')
  }

  // 3) Devices 节点范围失败、分页失败与重试恢复（绝不显示“暂无未记录的实例”）
  {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'devices_scope'
    state.nodesFail = true
    state.nodesPage2Fail = false
    state.nodesTotal = 30
    state.orphanQueries = []

    await page.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
    await page.getByRole('tab', { name: '未记录的实例' }).click()
    await page.getByText('设备列表加载失败，无法判断').first().waitFor({ state: 'visible', timeout: 8000 })
    assert.equal(
      await page.getByText('暂无未记录的实例').count(),
      0,
      'must never show 暂无未记录的实例 when nodes scope failed',
    )
    assert.equal(state.orphanQueries.length, 0)

    // 修复 /nodes 并点击“重试加载设备列表” -> 触发 /nodes + /nodes/nod_p1_1/orphans
    state.nodesFail = false
    await page.getByRole('button', { name: '重试加载设备列表' }).click()
    await page.getByText('暂无未记录的实例').waitFor({ state: 'visible', timeout: 8000 })
    assert.equal(state.orphanQueries.includes('nod_p1_1'), true)

    // 切回设备列表，点第 2 页且让第 2 页 /nodes 失败 -> 不应再查第 1 页旧设备的 orphans，再切未记录标签仍报“无法判断”
    await page.getByRole('tab', { name: /设备列表/ }).click()
    const queriesBeforePage2 = state.orphanQueries.length
    state.nodesPage2Fail = true
    await page.locator('.n-pagination-item').filter({ hasText: '2' }).first().click()
    await page.getByText('mock nodes failure').first().waitFor({ state: 'visible', timeout: 8000 })
    assert.equal(
      state.orphanQueries.length,
      queriesBeforePage2,
      'page 2 /nodes failure must not scan orphans against stale page 1 nodes',
    )
    await page.getByRole('tab', { name: '未记录的实例' }).click()
    await page.getByText('设备列表加载失败，无法判断').first().waitFor({ state: 'visible', timeout: 8000 })
    assert.equal(await page.getByText('暂无未记录的实例').count(), 0)
    await ctx.close()
    console.log('✓ Case 3: Devices nodes scope failure, pagination and retry passed')
  }

  // 3b) Devices 旧范围 orphans 扫描仍在途时，node.changed 触发新 /nodes 且失败 -> 迟到扫描不得写回旧行
  {
    resetWsState()
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'devices_scope'
    state.nodesFail = false
    state.nodesPage2Fail = false
    state.nodesTotal = 1
    state.orphanQueries = []
    state.orphanHangNext = true
    state.releaseSlowOrphan = null
    state.slowOrphanFinished = false

    await page.goto(`${baseUrl}/devices`, { waitUntil: 'domcontentloaded' })
    const waitScan = Date.now()
    while (!state.releaseSlowOrphan) {
      if (Date.now() - waitScan > 8000) throw new Error('slow orphan scan did not start')
      await new Promise((r) => setTimeout(r, 20))
    }
    await page.getByRole('tab', { name: '未记录的实例' }).click()

    // 旧扫描仍在途：让下一次 /nodes 失败，并通过 node.changed 触发重新加载范围
    await waitForTopicSubscribed('node.changed')
    state.nodesFail = true
    pushWsEvent('node.changed', 'nod_p1_1')
    await page.getByText('设备列表加载失败，无法判断').first().waitFor({ state: 'visible', timeout: 8000 })

    // 放行迟到的旧范围 orphans 扫描（返回 orphan-stale-01）-> 必须被丢弃且表格不展示旧行
    state.releaseSlowOrphan()
    const waitDone = Date.now()
    while (!state.slowOrphanFinished) {
      if (Date.now() - waitDone > 5000) throw new Error('slow orphan scan did not settle')
      await new Promise((r) => setTimeout(r, 20))
    }
    await new Promise((r) => setTimeout(r, 150))
    assert.equal(
      await page.getByText('orphan-stale-01').count(),
      0,
      'late stale orphan scan must not populate table after nodes scope failed',
    )
    assert.equal(await page.getByText('暂无未记录的实例').count(), 0)
    await page.getByText('设备列表加载失败，无法判断').first().waitFor({ state: 'visible', timeout: 5000 })
    await ctx.close()
    console.log('✓ Case 3b: Late orphan scan discarded after nodes scope reload failed')
  }

  // 4) Tunnels 详情抽屉内实时同步新增访问端
  {
    resetWsState()
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'default'
    state.visitorsList = []
    state.visitorsCallCount = 0

    await page.goto(`${baseUrl}/tunnels`, { waitUntil: 'networkidle' })
    await page.locator('tr').filter({ hasText: 'priv-ssh-stcp' }).first().click()
    await page.getByText('关联访问端 (0)').waitFor({ state: 'visible', timeout: 8000 })
    await page.getByText('尚未创建指向此隧道的访问端。').waitFor({ state: 'visible', timeout: 5000 })

    // 打开详情抽屉期间推送 tunnel.changed，后端新增一个访问端 -> 抽屉内直接刷新出现
    state.visitorsList = [
      {
        id: 'vis_new_1',
        node_id: 'nod_hk',
        node_name: 'hk-node-01',
        tunnel_id: 'tun_stcp_1',
        name: 'office-ssh-visitor',
        bind_addr: '127.0.0.1',
        bind_port: 6022,
        sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
      },
    ]
    await waitForTopicSubscribed('tunnel.changed')
    pushWsEvent('tunnel.changed', 'tun_stcp_1')
    await page.getByText('关联访问端 (1)').waitFor({ state: 'visible', timeout: 8000 })
    await page.getByText('office-ssh-visitor').waitFor({ state: 'visible', timeout: 5000 })
    await ctx.close()
    console.log('✓ Case 4: Tunnels detail drawer updated visitor in place')
  }

  // 5) 会话失效（WS 4401）+ 导入草稿强制跳转 /login（不弹窗、不落存储、区分未提交与结果未知；普通离开仍确认）
  {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'default'
    state.confirmHang = false

    await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await page.getByRole('button', { name: '导入现有配置' }).click()
    const textarea = page.locator('textarea').first()
    await textarea.waitFor({ state: 'visible', timeout: 8000 })
    await textarea.fill('bindPort = 7000\nauth.token = "secret-draft-token-no-storage"')

    // 5a) 普通点击路由应弹 confirm，点取消后应留在 /frps 保留草稿
    let confirmCount = 0
    const onDialogDismiss = (d) => {
      confirmCount += 1
      void d.dismiss()
    }
    page.on('dialog', onDialogDismiss)
    await page.getByRole('link', { name: '隧道', exact: true }).dispatchEvent('click')
    await new Promise((r) => setTimeout(r, 150))
    assert.equal(confirmCount, 1, 'ordinary navigation with draft must prompt window.confirm')
    assert.equal(new URL(page.url()).pathname, '/frps')
    assert.equal(await textarea.inputValue(), 'bindPort = 7000\nauth.token = "secret-draft-token-no-storage"')
    page.off('dialog', onDialogDismiss)

    // 5b) WS 4401 会话失效 -> 不得弹 confirm 拦截，强制跳转 /login 并展示正确提示、且存储无草稿
    await waitForWsConnected()
    let forcedDialogCount = 0
    page.on('dialog', (d) => {
      forcedDialogCount += 1
      void d.dismiss()
    })
    closeAllWs(4401, 'unauthorized')
    await page.waitForURL((u) => u.pathname === '/login', { timeout: 8000 })
    assert.equal(forcedDialogCount, 0, '4401 forced auth redirect must bypass leave confirm')
    await page.getByText('登录已失效，未提交的导入内容需要重新填写').waitFor({ state: 'visible', timeout: 5000 })
    const storageDump = await page.evaluate(() => ({
      ls: JSON.stringify(localStorage),
      ss: JSON.stringify(sessionStorage),
    }))
    assert.equal(storageDump.ls.includes('secret-draft-token'), false)
    assert.equal(storageDump.ss.includes('secret-draft-token'), false)
    await ctx.close()
    console.log('✓ Case 5a/5b: Ordinary confirm kept, 4401 bypassed confirm & showed draft-lost notice with clean storage')
  }

  // 5c) 导入正在提交/结果待确认期间 WS 4401 -> /login 提示“提交结果未知，请登录后先核对实例和隧道”
  {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'default'
    state.confirmHang = true

    await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await page.getByRole('button', { name: '导入现有配置' }).click()
    const textarea = page.locator('textarea').first()
    await textarea.waitFor({ state: 'visible', timeout: 8000 })
    await textarea.fill('bindPort = 7000\nauth.token = "submit-in-flight-token"')
    await page.getByRole('button', { name: '下一步：选择目标设备' }).click()
    await page.locator('#import-node-select').click()
    await page.locator('.n-base-select-option').filter({ hasText: 'hk-node-01' }).first().click()
    await page.getByRole('button', { name: '下一步：查看预览明细' }).click()
    await page.getByRole('button', { name: '下一步：确认导入' }).waitFor({ state: 'visible', timeout: 8000 })
    await page.getByRole('button', { name: '下一步：确认导入' }).click()
    await page.getByText('我已确认：导入后实例为停止状态').click()
    await page.getByRole('button', { name: '确认并执行导入' }).click()

    // 提交在途（confirming = true）期间收到 4401
    await waitForWsConnected()
    await new Promise((r) => setTimeout(r, 150))
    closeAllWs(4401, 'unauthorized')
    await page.waitForURL((u) => u.pathname === '/login', { timeout: 8000 })
    await page.getByText('提交结果未知，请登录后先核对实例和隧道').waitFor({ state: 'visible', timeout: 5000 })
    await ctx.close()
    console.log('✓ Case 5c: 4401 during in-flight confirm showed uncertain notice')
  }

  // 5d) 4401 + 导入草稿 + 登录页 chunk 首次 404 -> 恢复后点“重试打开”进入 /login，不得再弹离开确认框
  {
    resetWsState()
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'default'
    state.confirmHang = false

    let failLoginChunk = true
    const loginHandler = async (route) => {
      if (failLoginChunk) {
        await route.fulfill({ status: 404, contentType: 'text/plain', body: 'Not Found' })
      } else {
        await route.continue()
      }
    }
    await page.route('**/assets/LoginView-*.js*', loginHandler)

    await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await page.getByRole('button', { name: '导入现有配置' }).click()
    const textarea = page.locator('textarea').first()
    await textarea.waitFor({ state: 'visible', timeout: 8000 })
    await textarea.fill('bindPort = 7000\nauth.token = "draft-during-login-404"')

    await waitForWsConnected()
    let dialogCount = 0
    page.on('dialog', (d) => {
      dialogCount += 1
      void d.dismiss()
    })

    closeAllWs(4401, 'unauthorized')
    await page.getByText('页面打开失败', { exact: true }).waitFor({ state: 'visible', timeout: 8000 })
    assert.equal(new URL(page.url()).pathname, '/frps')
    assert.equal(await textarea.inputValue(), 'bindPort = 7000\nauth.token = "draft-during-login-404"')

    failLoginChunk = false
    await page.getByRole('button', { name: '重试打开' }).click()
    await page.waitForURL((u) => u.pathname === '/login', { timeout: 8000 })
    assert.equal(dialogCount, 0, 'retrying forced login redirect must never prompt leave confirm')
    await page.getByText('登录已失效，未提交的导入内容需要重新填写').waitFor({ state: 'visible', timeout: 5000 })
    await page.unroute('**/assets/LoginView-*.js*', loginHandler)
    await ctx.close()
    console.log('✓ Case 5d: 4401 + LoginView 404 retry bypassed leave confirm and showed draft notice')
  }

  // 5e) 主动退出登录：退出前应提醒草稿，取消留原页；确认退出后不再弹第二次确认
  {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await ctx.newPage()
    state.mode = 'default'
    state.logoutCalls = 0

    await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await page.getByRole('button', { name: '导入现有配置' }).click()
    const textarea = page.locator('textarea').first()
    await textarea.waitFor({ state: 'visible', timeout: 8000 })
    await textarea.fill('bindPort = 7000\nauth.token = "active-logout-draft"')

    let action = 'dismiss'
    let confirmCount = 0
    page.on('dialog', (d) => {
      confirmCount += 1
      if (action === 'dismiss') void d.dismiss()
      else void d.accept()
    })

    // 先取消主动退出 -> 留在 /frps 且不发 logout 请求
    await page.getByRole('button', { name: /管理员菜单/ }).dispatchEvent('click')
    await page.getByText('退出登录').waitFor({ state: 'visible', timeout: 5000 })
    await page.getByText('退出登录').click()
    await new Promise((r) => setTimeout(r, 150))
    assert.equal(confirmCount, 1)
    assert.equal(state.logoutCalls, 0)
    assert.equal(new URL(page.url()).pathname, '/frps')

    // 再确认退出 -> 调用 1 次 logout 且进入 /login，期间不再弹第 2 次确认框
    action = 'accept'
    await page.getByRole('button', { name: /管理员菜单/ }).dispatchEvent('click')
    await page.getByText('退出登录').waitFor({ state: 'visible', timeout: 5000 })
    await page.getByText('退出登录').click()
    await page.waitForURL((u) => u.pathname === '/login', { timeout: 8000 })
    assert.equal(state.logoutCalls, 1)
    assert.equal(confirmCount, 2, 'confirming logout must prompt once before logout and never again in guard')
    await ctx.close()
    console.log('✓ Case 5e: Active logout warned once before logout and never prompted twice')
  }

  // 5f) /auth/me 返回 503（session.status === 'unavailable'）且其他接口正常时，普通离开仍应弹确认保护草稿
  {
    state.authMe503 = true
    state.mode = 'default'
    try {
      for (const viewPath of ['/frps', '/devices']) {
        const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
        const page = await ctx.newPage()
        await page.goto(`${baseUrl}${viewPath}`, { waitUntil: 'networkidle' })
        await page.getByRole('button', { name: '导入现有配置' }).click()
        const textarea = page.locator('textarea').first()
        await textarea.waitFor({ state: 'visible', timeout: 8000 })
        await textarea.fill('bindPort = 7000\nauth.token = "keep-when-auth-503"')

        let confirmCount = 0
        page.on('dialog', (d) => {
          confirmCount += 1
          void d.dismiss()
        })
        await page.getByRole('link', { name: '隧道', exact: true }).dispatchEvent('click')
        await new Promise((r) => setTimeout(r, 150))
        assert.equal(confirmCount, 1, `${viewPath} must still warn before leaving when /auth/me is 503 unavailable`)
        assert.equal(new URL(page.url()).pathname, viewPath)
        assert.equal(await textarea.inputValue(), 'bindPort = 7000\nauth.token = "keep-when-auth-503"')
        await ctx.close()
      }
    } finally {
      state.authMe503 = false
    }
    console.log('✓ Case 5f: /auth/me 503 unavailable still protected import draft with leave confirm on FrpsView and DevicesView')
  }

  // 6) 1440 / 768 / 360 响应式布局与零页面错误巡检
  {
    for (const vp of [
      { width: 1440, height: 900 },
      { width: 768, height: 1024 },
      { width: 360, height: 780 },
    ]) {
      const ctx = await browser.newContext({ viewport: vp })
      const page = await ctx.newPage()
      const pageErrors = []
      page.on('pageerror', (err) => pageErrors.push(err.message))
      for (const routePath of ['/', '/frps', '/devices', '/tunnels']) {
        await page.goto(`${baseUrl}${routePath}`, { waitUntil: 'networkidle' })
        const overflow = await page.evaluate(
          () => document.documentElement.scrollWidth > window.innerWidth + 1,
        )
        assert.equal(overflow, false, `${routePath} overflowed at ${vp.width}px`)
      }
      assert.deepEqual(pageErrors, [], `unexpected pageerror at ${vp.width}px`)
      await ctx.close()
    }
    console.log('✓ Case 6: 1440 / 768 / 360px responsive layout & zero pageerror passed')
  }

  console.log('ALL_PR33_REGRESSIONS_PASSED')
} finally {
  await browser.close()
  server.close()
}
