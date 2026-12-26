import http from 'node:http'
import crypto from 'node:crypto'
import fs from 'node:fs'
import path from 'node:path'
import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'

const pwEntry =
  process.env.PLAYWRIGHT_CORE || '/tmp/pw/node_modules/playwright-core/index.mjs'
const { chromium } = await import(pathToFileURL(pwEntry).href)

const DIST_DIR = process.env.DIST_DIR || path.resolve(process.cwd(), 'dist')
const TEST_PORT = Number(process.env.TEST_PORT || 4179)

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.json': 'application/json; charset=utf-8',
  '.woff2': 'font/woff2',
}

const fmtPos = (n) => n.toString(16).padStart(32, '0')
const nowIso = (offsetMs = 0) => new Date(Date.now() + offsetMs).toISOString()

function mkLine(id, posNum, level = 'info', text = `line-${id}`) {
  return { id, pos: fmtPos(posNum), time: nowIso(), level, text }
}

function sendJson(res, status, data) {
  res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8' })
  res.end(JSON.stringify(data))
}

function createMockServer() {
  const state = {
    nodeOnline: true,
    wsConnectCount: 0,
    ins1Mode: 'initial', // 'initial' | 'batch_recon'
    insTimeout15Calls: 0,
    eventsCalls: 0,
    activeSockets: new Set(),
  }

  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url || '/', 'http://127.0.0.1')
    const p = url.pathname

    if (p.startsWith('/api/v1/')) {
      if (p === '/api/v1/auth/setup') return sendJson(res, 200, { initialized: true })
      if (p === '/api/v1/auth/me') {
        return sendJson(res, 200, {
          username: 'admin',
          totp_enabled: false,
          session_expires_at: nowIso(86400_000),
        })
      }
      if (p === '/api/v1/settings') {
        return sendJson(res, 200, {
          public_url: 'https://panel.example.com',
          timezone: 'Asia/Shanghai',
          frp_download_mirror: '',
          event_retention_days: 30,
          audit_retention_days: 90,
          hourly_stats_days: 30,
          daily_stats_days: 365,
        })
      }
      if (p === '/api/v1/nodes') {
        return sendJson(res, 200, {
          page: 1,
          page_size: 100,
          total: 1,
          items: [
            {
              id: 'nod_1',
              name: 'node-1',
              role: 'hybrid',
              remark: '',
              hostname: 'node-1',
              os: 'linux',
              arch: 'amd64',
              agent_version: '0.1.0',
              capabilities: ['logs', 'upgrade'],
              online: state.nodeOnline,
              credential_status: 'active',
              last_ip: '198.51.100.1',
              last_seen_at: nowIso(),
              created_at: nowIso(-3600_000),
            },
          ],
        })
      }
      if (p === '/api/v1/instances') {
        const makeIns = (id, kind, name) => ({
          id,
          node_id: 'nod_1',
          node_name: 'node-1',
          kind,
          name,
          desired_state: 'running',
          state: state.nodeOnline ? 'running' : 'unknown',
          desired_version: '0.72.1',
          version: '0.72.1',
          sync: { status: 'synced', latest_revision: 1, applied_revision: 1 },
          last_error: '',
          status_at: nowIso(),
        })
        return sendJson(res, 200, {
          items: [
            makeIns('ins_http_first', 'frps', 'http-first-frps'),
            makeIns('ins_1', 'frps', 'main-frps'),
            makeIns('ins_hist_gap', 'frpc', 'hist-gap-frpc'),
            makeIns('ins_slow', 'frpc', 'slow-frpc'),
            makeIns('ins_fast', 'frpc', 'fast-frpc'),
            makeIns('ins_timeout15', 'frpc', 'timeout15-frpc'),
          ],
        })
      }

      if (p === '/api/v1/instances/ins_hist_gap/logs') {
        const cursor = url.searchParams.get('cursor') || ''
        if (!cursor) {
          return sendJson(res, 200, {
            pos_epoch: 'ep_hg_1',
            lines: [mkLine('HG_NEW', 10, 'info', 'hist-gap-newer')],
            covered: { start: fmtPos(10), end: fmtPos(12) },
            next_cursor: 'cur_gap_old',
          })
        }
        if (cursor === 'cur_gap_old') {
          return sendJson(res, 200, {
            pos_epoch: 'ep_hg_1',
            lines: [mkLine('HG_OLD', 1, 'info', 'hist-gap-older')],
            covered: { start: fmtPos(1), end: fmtPos(3) },
            next_cursor: 'cur_dead_422',
          })
        }
        if (cursor === 'cur_dead_422') {
          return sendJson(res, 422, {
            error: { code: 'validation_failed', message: '历史游标已失效', request_id: 'r422' },
          })
        }
      }

      if (p === '/api/v1/events') {
        state.eventsCalls += 1
        const callNo = state.eventsCalls
        await new Promise((r) => setTimeout(r, 1500))
        return sendJson(res, 200, {
          page: 1,
          page_size: 20,
          total: 1,
          items: [
            {
              id: `evt_${callNo}`,
              node_id: 'nod_1',
              node_name: 'node-1',
              level: 'info',
              type: 'agent.online',
              message: `slow-event-rendered-${callNo}`,
              occurred_at: nowIso(),
            },
          ],
        })
      }

      if (p === '/api/v1/instances/ins_http_first/logs') {
        return sendJson(res, 200, {
          pos_epoch: 'ep_hf_1',
          lines: [mkLine('HF2', 2, 'info', 'http-first-L2'), mkLine('HF3', 3, 'info', 'http-first-L3')],
          covered: { start: fmtPos(2), end: fmtPos(4) },
          next_cursor: null,
        })
      }

      if (p === '/api/v1/instances/ins_1/logs') {
        const cursor = url.searchParams.get('cursor') || ''
        if (cursor === 'cur_hist_1') {
          await new Promise((r) => setTimeout(r, 450))
          return sendJson(res, 200, {
            pos_epoch: 'ep_1',
            lines: [mkLine('H_OLD_1', 2, 'info', 'history-page-older-1')],
            covered: { start: fmtPos(2), end: fmtPos(4) },
            next_cursor: 'cur_hist_2',
          })
        }
        if (cursor === 'cur_hist_2') {
          return sendJson(res, 200, {
            pos_epoch: 'ep_1',
            lines: [mkLine('H_OLD_0', 1, 'info', 'history-page-older-0')],
            covered: { start: fmtPos(1), end: fmtPos(2) },
            next_cursor: null,
          })
        }
        if (state.ins1Mode === 'batch_recon') {
          return sendJson(res, 200, {
            pos_epoch: 'ep_1',
            lines: [
              mkLine('L4', 4, 'info', 'ins1-line-4'),
              mkLine('L5', 5, 'info', 'ins1-line-5'),
              mkLine('BATCH_PRE', 6, 'info', 'pre-disc-batch-line'),
              mkLine('GAP_MID', 7, 'warn', 'missed-during-disc-line'),
              mkLine('BATCH_POST', 8, 'info', 'post-recon-batch-line'),
            ],
            covered: { start: fmtPos(4), end: fmtPos(9) },
            next_cursor: 'cur_hist_1',
          })
        }
        return sendJson(res, 200, {
          pos_epoch: 'ep_1',
          lines: [mkLine('L4', 4, 'info', 'ins1-line-4'), mkLine('L5', 5, 'info', 'ins1-line-5')],
          covered: { start: fmtPos(4), end: fmtPos(6) },
          next_cursor: 'cur_hist_1',
        })
      }

      if (p === '/api/v1/instances/ins_slow/logs') {
        await new Promise((r) => setTimeout(r, 900))
        if (!res.destroyed) {
          return sendJson(res, 200, {
            pos_epoch: 'ep_s',
            lines: [mkLine('SLOW_1', 1, 'info', 'ins-slow-stale-line')],
            covered: { start: fmtPos(1), end: fmtPos(2) },
            next_cursor: null,
          })
        }
        return
      }

      if (p === '/api/v1/instances/ins_fast/logs') {
        await new Promise((r) => setTimeout(r, 30))
        return sendJson(res, 200, {
          pos_epoch: 'ep_f',
          lines: [mkLine('FAST_1', 1, 'info', 'ins-fast-ok-line')],
          covered: { start: fmtPos(1), end: fmtPos(2) },
          next_cursor: null,
        })
      }

      if (p === '/api/v1/instances/ins_timeout15/logs') {
        state.insTimeout15Calls += 1
        if (state.insTimeout15Calls === 1) {
          await new Promise((r) => setTimeout(r, 17_000))
          if (!res.destroyed) {
            return sendJson(res, 200, {
              pos_epoch: 'ep_t',
              lines: [mkLine('NEVER', 1, 'info', 'never-used')],
              covered: { start: fmtPos(1), end: fmtPos(2) },
              next_cursor: null,
            })
          }
          return
        }
        return sendJson(res, 200, {
          pos_epoch: 'ep_t',
          lines: [mkLine('T15_OK', 1, 'info', 'timeout15-recovered')],
          covered: { start: fmtPos(1), end: fmtPos(2) },
          next_cursor: null,
        })
      }

      return sendJson(res, 501, { error: { code: 'not_implemented', message: '未实现', request_id: 'r501' } })
    }

    let filePath = path.join(DIST_DIR, p === '/' ? 'index.html' : p)
    if (!fs.existsSync(filePath) || fs.statSync(filePath).isDirectory()) {
      filePath = path.join(DIST_DIR, 'index.html')
    }
    const ext = path.extname(filePath)
    res.writeHead(200, { 'Content-Type': MIME[ext] || 'application/octet-stream' })
    fs.createReadStream(filePath).pipe(res)
  })

  server.on('upgrade', (req, socket) => {
    const key = req.headers['sec-websocket-key']
    if (!key) return socket.destroy()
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
    state.wsConnectCount += 1
    const sendFrame = (obj) => {
      if (socket.destroyed || !socket.writable) return
      const buf = Buffer.from(JSON.stringify(obj), 'utf8')
      let header
      if (buf.length < 126) header = Buffer.from([0x81, buf.length])
      else {
        header = Buffer.alloc(4)
        header[0] = 0x81
        header[1] = 126
        header.writeUInt16BE(buf.length, 2)
      }
      try {
        socket.write(Buffer.concat([header, buf]))
      } catch {
        // ignore half-closed socket
      }
    }
    const clientObj = { socket, send: sendFrame }
    state.activeSockets.add(clientObj)
    socket.on('close', () => state.activeSockets.delete(clientObj))
    socket.on('error', () => state.activeSockets.delete(clientObj))

    setTimeout(() => sendFrame({ type: 'ready' }), state.wsConnectCount === 1 ? 150 : 30)

    let rxBuf = Buffer.alloc(0)
    socket.on('data', (chunk) => {
      rxBuf = Buffer.concat([rxBuf, chunk])
      while (rxBuf.length >= 2) {
        const opcode = rxBuf[0] & 0x0f
        const masked = (rxBuf[1] & 0x80) !== 0
        let len = rxBuf[1] & 0x7f
        let offset = 2
        if (len === 126) {
          if (rxBuf.length < 4) break
          len = rxBuf.readUInt16BE(2)
          offset = 4
        } else if (len === 127) {
          if (rxBuf.length < 10) break
          len = Number(rxBuf.readBigUInt64BE(2))
          offset = 10
        }
        const totalNeed = offset + (masked ? 4 : 0) + len
        if (rxBuf.length < totalNeed) break
        let text = ''
        if (masked) {
          const mask = rxBuf.subarray(offset, offset + 4)
          const payload = rxBuf.subarray(offset + 4, totalNeed)
          const out = Buffer.alloc(len)
          for (let i = 0; i < len; i += 1) out[i] = payload[i] ^ mask[i % 4]
          text = out.toString('utf8')
        } else {
          text = rxBuf.subarray(offset, totalNeed).toString('utf8')
        }
        rxBuf = rxBuf.subarray(totalNeed)
        if (opcode !== 1) continue
        try {
          const msg = JSON.parse(text)
          if (msg.type === 'subscribe' && Array.isArray(msg.topics)) {
            for (const topic of msg.topics) {
              if (!topic.startsWith('logs:')) continue
              const reqId = msg.request_id || 'missing'
              setTimeout(() => {
                sendFrame({ type: 'subscribed', topic, request_id: reqId })
                if (topic === 'logs:ins_http_first') {
                  // 故意在 HTTP 快照 [L2, L3] 返回后延迟 220ms 才推送更早的 L1 与更晚的 L4
                  setTimeout(() => {
                    sendFrame({
                      type: 'event',
                      topic,
                      entity_id: 'ins_http_first',
                      at: nowIso(),
                      data: {
                        pos_epoch: 'ep_hf_1',
                        lines: [mkLine('HF1', 1, 'info', 'ws-delayed-L1')],
                        dropped: 0,
                        covered: { start: fmtPos(1), end: fmtPos(2) },
                      },
                    })
                    setTimeout(() => {
                      sendFrame({
                        type: 'event',
                        topic,
                        entity_id: 'ins_http_first',
                        at: nowIso(),
                        data: {
                          pos_epoch: 'ep_hf_1',
                          lines: [mkLine('HF4', 4, 'info', 'ws-next-L4')],
                          dropped: 0,
                          covered: { start: fmtPos(4), end: fmtPos(5) },
                        },
                      })
                    }, 80)
                  }, 220)
                } else if (topic === 'logs:ins_1' && state.ins1Mode === 'batch_recon') {
                  sendFrame({
                    type: 'event',
                    topic,
                    entity_id: 'ins_1',
                    at: nowIso(),
                    data: {
                      pos_epoch: 'ep_1',
                      lines: [mkLine('BATCH_POST', 8, 'info', 'post-recon-batch-line')],
                      dropped: 0,
                      covered: { start: fmtPos(8), end: fmtPos(9) },
                    },
                  })
                }
              }, 40)
            }
          }
        } catch {
          // ignore
        }
      }
    })
  })

  return { server, state }
}

async function run() {
  const { server, state } = createMockServer()
  await new Promise((resolve) => server.listen(TEST_PORT, '127.0.0.1', resolve))
  const browser = await chromium.launch({
    executablePath: '/ms-playwright/chromium-1169/chrome-linux/chrome',
    headless: true,
    args: ['--no-sandbox', '--disable-dev-shm-usage'],
  })

  const errors = []
  const baseUrl = `http://127.0.0.1:${TEST_PORT}`
  try {
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const page = await context.newPage()
    page.on('pageerror', (err) => errors.push(`pageerror: ${err.message}`))
    page.on('console', (msg) => {
      if (msg.type() === 'error') errors.push(`console.error: ${msg.text()}`)
    })

    // 1. 历史响应先于实时到达（HTTP 返回 L2..L3，随后 WS 推来更旧的 L1 与 L4，按 pos 正确排序无倒序、无断档）
    await page.goto(`${baseUrl}/logs?instance_id=ins_http_first`, { waitUntil: 'domcontentloaded' })
    await page.getByText('ws-next-L4').waitFor({ timeout: 4000 })
    const hfTxt = await page.locator('.log-viewport').innerText()
    const i1 = hfTxt.indexOf('ws-delayed-L1')
    const i2 = hfTxt.indexOf('http-first-L2')
    const i3 = hfTxt.indexOf('http-first-L3')
    const i4 = hfTxt.indexOf('ws-next-L4')
    assert.ok(i1 >= 0 && i2 > i1 && i3 > i2 && i4 > i3, `HTTP-before-WS order wrong: ${hfTxt}`)
    assert.ok(!hfTxt.includes('此处可能有日志未显示'), 'Covered HTTP+WS should have zero gaps')

    // 2. 合批边界（<100ms 批次在 WS 断线前冲刷）+ 3. 设备上下线保留独立历史与游标
    await page.goto(`${baseUrl}/logs?instance_id=ins_1`, { waitUntil: 'domcontentloaded' })
    await page.getByText('ins1-line-5').waitFor({ timeout: 3000 })

    // 2a. 未满 100ms 的实时块紧接 WS 断开
    state.ins1Mode = 'batch_recon'
    for (const c of state.activeSockets) {
      c.send({
        type: 'event',
        topic: 'logs:ins_1',
        entity_id: 'ins_1',
        at: nowIso(),
        data: {
          pos_epoch: 'ep_1',
          lines: [mkLine('BATCH_PRE', 6, 'info', 'pre-disc-batch-line')],
          dropped: 0,
          covered: { start: fmtPos(6), end: fmtPos(7) },
        },
      })
    }
    await page.waitForTimeout(15)
    for (const c of state.activeSockets) c.socket.destroy()
    await page.getByText('missed-during-disc-line').waitFor({ timeout: 4000 })

    // 3a. 进入独立历史，翻页途中触发设备离线再恢复上线 -> 保留历史与游标
    await page.getByRole('button', { name: '查看历史' }).first().click()
    await page.getByText('ins1-line-4').waitFor({ timeout: 2000 })
    await page.getByRole('button', { name: '加载更早历史' }).click()
    await page.waitForTimeout(100)
    state.nodeOnline = false
    for (const c of state.activeSockets) {
      c.send({ type: 'event', topic: 'node.changed', entity_id: 'nod_1', at: nowIso() })
    }
    await page.getByText('history-page-older-1').waitFor({ timeout: 3000 })
    await page.getByText('节点当前离线，已保留当前历史记录与游标').waitFor({ timeout: 3000 })
    assert.ok(
      await page.getByRole('button', { name: '回到实时' }).isVisible(),
      'Device offline kicked user out of independent history view!',
    )

    // 节点恢复上线后，继续用保留的 cur_hist_2 翻上一页，再回到实时
    state.nodeOnline = true
    for (const c of state.activeSockets) {
      c.send({ type: 'event', topic: 'node.changed', entity_id: 'nod_1', at: nowIso() })
    }
    await page.waitForTimeout(1000)
    await page.getByRole('button', { name: '加载更早历史' }).click()
    await page.getByText('history-page-older-0').waitFor({ timeout: 3000 })
    await page.getByRole('button', { name: '回到实时' }).click()
    await page.getByText('post-recon-batch-line').waitFor({ timeout: 2000 })

    // 4. 在途换实例：ins_slow 响应尚未回来前切到 ins_fast，旧响应必须被丢弃
    await page.goto(`${baseUrl}/logs?instance_id=ins_slow`, { waitUntil: 'domcontentloaded' })
    await page.waitForTimeout(150)
    await page.locator('.filter-instance').click()
    await page.getByText('[frpc] fast-frpc').click()
    await page.getByText('ins-fast-ok-line').waitFor({ timeout: 3000 })
    await page.waitForTimeout(1000)
    const fastTxt = await page.locator('.log-viewport').innerText()
    assert.ok(!fastTxt.includes('ins-slow-stale-line'), 'Stale response leaked after switching instance')

    // 5. 15 秒超时释放槽并支持重新补齐
    await page.goto(`${baseUrl}/logs?instance_id=ins_timeout15`, { waitUntil: 'domcontentloaded' })
    await page.getByText('实时窗口同步失败：日志请求超时（15 秒）').waitFor({ timeout: 17_500 })
    await page.getByRole('button', { name: '重新补齐' }).click()
    await page.getByText('timeout15-recovered').waitFor({ timeout: 3000 })

    // 6. 独立历史页不连续显示「此处可能缺少日志」且 422 游标失效保留已加载内容并提供「重新打开历史」
    await page.goto(`${baseUrl}/logs?instance_id=ins_hist_gap`, { waitUntil: 'domcontentloaded' })
    await page.getByText('hist-gap-newer').waitFor({ timeout: 3000 })
    await page.getByRole('button', { name: '查看历史' }).first().click()
    await page.getByRole('button', { name: '加载更早历史' }).click()
    await page.getByText('此处可能缺少日志').waitFor({ timeout: 3000 })
    await page.getByText('hist-gap-older').waitFor({ timeout: 3000 })
    await page.getByRole('button', { name: '加载更早历史' }).click()
    await page.getByRole('button', { name: '重新打开历史' }).waitFor({ timeout: 3000 })
    await page.getByText('hist-gap-older').waitFor({ timeout: 1000 })

    // 7. 节点事件页 1.5 秒慢响应配合持续 node.event 通知不自取消，首请求成功渲染且补查更新
    await page.goto(`${baseUrl}/logs?tab=events`, { waitUntil: 'domcontentloaded' })
    const eventSpam = setInterval(() => {
      for (const c of state.activeSockets) {
        c.send({ type: 'event', topic: 'node.event', entity_id: 'nod_1', at: nowIso() })
      }
    }, 350)
    try {
      await page.getByText('slow-event-rendered-1').waitFor({ timeout: 4000 })
    } finally {
      clearInterval(eventSpam)
    }

    // 8. 360px 移动端视口无横向溢出
    await page.setViewportSize({ width: 360, height: 800 })
    await page.goto(`${baseUrl}/logs?instance_id=ins_1`, { waitUntil: 'networkidle' })
    assert.equal(
      await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth),
      false,
      '360px horizontal overflow on /logs',
    )

    await context.close()
  } finally {
    await browser.close()
    server.close()
  }

  const realErrors = errors.filter(
    (e) =>
      !e.includes('ERR_ABORTED') &&
      !e.includes('WebSocket connection') &&
      !e.includes('15 秒') &&
      !e.includes('status of 422'),
  )
  console.log('LOGS_BROWSER_TESTS_PASSED', JSON.stringify({ realErrors }))
  if (realErrors.length > 0) process.exitCode = 1
}

run().catch((err) => {
  console.error('LOGS_BROWSER_TESTS_FAILED:', err)
  process.exit(1)
})
