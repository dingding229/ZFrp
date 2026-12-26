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

async function readJsonBody(req) {
  const chunks = []
  for await (const c of req) chunks.push(c)
  const raw = Buffer.concat(chunks).toString('utf8')
  return raw ? JSON.parse(raw) : {}
}

function createMockServer() {
  const state = {
    nodeOnline: true,
    wsConnectCount: 0,
    ins1Mode: 'initial', // 'initial' | 'batch_recon'
    insTimeout15Calls: 0,
    eventsCalls: 0,
    hist409Once: true,
    activeSockets: new Set(),
    channelPatches: [],
    rulePatches: [],
    channels: [
      {
        id: 'ch_wh_nosec',
        name: 'webhook-no-sec',
        type: 'webhook',
        enabled: true,
        webhook: { url_masked: 'https://hooks.example.com/old', has_signing_secret: false },
        last_error: null,
        last_error_at: null,
        created_at: nowIso(-3600_000),
        updated_at: nowIso(-3600_000),
      },
      {
        id: 'ch_smtp_nopwd',
        name: 'smtp-no-pwd',
        type: 'email',
        enabled: true,
        email: {
          host: 'smtp.example.com',
          port: 587,
          security: 'starttls',
          username: 'mailer@example.com',
          has_password: false,
          from: 'noreply@example.com',
          to: ['ops@example.com'],
        },
        last_error: null,
        last_error_at: null,
        created_at: nowIso(-3600_000),
        updated_at: nowIso(-3600_000),
      },
      {
        id: 'ch_tg_1',
        name: 'tg-chan',
        type: 'telegram',
        enabled: true,
        telegram: { chat_id: '-1001234', has_bot_token: true },
        last_error: null,
        last_error_at: null,
        created_at: nowIso(-3600_000),
        updated_at: nowIso(-3600_000),
      },
    ],
    rules: [
      {
        id: 'rule_unavail',
        name: 'node-offline-check',
        type: 'node_offline',
        enabled: true,
        target: {},
        params: { for_seconds: 60 },
        channel_ids: ['ch_wh_nosec'],
        source_status: 'unavailable',
        source_message: '未配置可用节点，当前不会触发',
        created_at: nowIso(-3600_000),
        updated_at: nowIso(-3600_000),
      },
    ],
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
          if (state.hist409Once) {
            state.hist409Once = false
            return sendJson(res, 409, {
              error: { code: 'node_offline', message: '节点当前离线', request_id: 'r409' },
            })
          }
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

      if (p === '/api/v1/frps') {
        return sendJson(res, 200, {
          items: [
            {
              id: 'frps_1',
              name: 'main-frps-svc',
              node_id: 'nod_1',
              bind_port: 7000,
              status: 'running',
            },
          ],
        })
      }

      if (p === '/api/v1/tunnels') {
        return sendJson(res, 200, {
          page: 1,
          page_size: 100,
          total: 1,
          items: [{ id: 'tun_1', name: 'ssh-tunnel', type: 'tcp' }],
        })
      }

      if (p === '/api/v1/alert-events') {
        return sendJson(res, 200, { page: 1, page_size: 20, total: 0, items: [] })
      }

      if (p === '/api/v1/alert-channels' && req.method === 'GET') {
        return sendJson(res, 200, { items: state.channels })
      }

      const chPatchMatch = p.match(/^\/api\/v1\/alert-channels\/([^/]+)$/)
      if (chPatchMatch && req.method === 'PATCH') {
        const chId = chPatchMatch[1]
        const body = await readJsonBody(req)
        state.channelPatches.push({ id: chId, body })
        const idx = state.channels.findIndex((c) => c.id === chId)
        if (idx >= 0) {
          state.channels[idx] = { ...state.channels[idx], ...body, updated_at: nowIso() }
          return sendJson(res, 200, state.channels[idx])
        }
        return sendJson(res, 404, { error: { code: 'not_found', message: 'not found' } })
      }

      const chTestMatch = p.match(/^\/api\/v1\/alert-channels\/([^/]+)\/test$/)
      if (chTestMatch && req.method === 'POST') {
        const chId = chTestMatch[1]
        const ch = state.channels.find((c) => c.id === chId)
        if (ch) {
          ch.last_error = 'SMTP auth timeout'
          ch.last_error_at = nowIso()
        }
        return sendJson(res, 200, { ok: true })
      }

      if (p === '/api/v1/alert-rules' && req.method === 'GET') {
        return sendJson(res, 200, { items: state.rules })
      }

      const rulePatchMatch = p.match(/^\/api\/v1\/alert-rules\/([^/]+)$/)
      if (rulePatchMatch && req.method === 'PATCH') {
        const ruleId = rulePatchMatch[1]
        const body = await readJsonBody(req)
        state.rulePatches.push({ id: ruleId, body })
        const idx = state.rules.findIndex((r) => r.id === ruleId)
        if (idx >= 0) {
          state.rules[idx] = { ...state.rules[idx], ...body, updated_at: nowIso() }
          return sendJson(res, 200, state.rules[idx])
        }
        return sendJson(res, 404, { error: { code: 'not_found', message: 'not found' } })
      }

      if (p === '/api/v1/frp-releases' && req.method === 'GET') {
        return sendJson(res, 200, {
          cache_status: 'stale',
          last_success_at: '2026-12-26T01:00:00Z',
          error_reason: 'rate_limited',
          items: [
            {
              version: '0.73.0',
              support: 'blocked',
              prerelease: false,
              published_at: '2026-12-20T00:00:00Z',
              notes_url: 'https://github.com/fatedier/frp/releases/tag/v0.73.0',
              platforms: ['linux/amd64'],
            },
            {
              version: '0.72.1',
              support: 'baseline',
              prerelease: false,
              published_at: '2026-12-10T00:00:00Z',
              notes_url: 'https://github.com/fatedier/frp/releases/tag/v0.72.1',
              platforms: ['linux/amd64'],
            },
            {
              version: '0.71.0',
              support: 'blocked',
              prerelease: false,
              published_at: '2026-11-01T00:00:00Z',
              notes_url: 'https://github.com/fatedier/frp/releases/tag/v0.71.0',
              platforms: ['linux/amd64'],
            },
          ],
        })
      }

      if (p === '/api/v1/frp-releases/refresh' && req.method === 'POST') {
        return sendJson(res, 200, {
          cache_status: 'stale',
          last_success_at: '2026-12-26T01:00:00Z',
          error_reason: 'partial_refresh',
          items: [
            {
              version: '0.73.0',
              support: 'blocked',
              prerelease: false,
              published_at: '2026-12-20T00:00:00Z',
              notes_url: 'https://github.com/fatedier/frp/releases/tag/v0.73.0',
              platforms: ['linux/amd64'],
            },
            {
              version: '0.72.1',
              support: 'baseline',
              prerelease: false,
              published_at: '2026-12-10T00:00:00Z',
              notes_url: 'https://github.com/fatedier/frp/releases/tag/v0.72.1',
              platforms: ['linux/amd64'],
            },
            {
              version: '0.71.0',
              support: 'blocked',
              prerelease: false,
              published_at: '2026-11-01T00:00:00Z',
              notes_url: 'https://github.com/fatedier/frp/releases/tag/v0.71.0',
              platforms: ['linux/amd64'],
            },
          ],
        })
      }

      if (p === '/api/v1/upgrades' && req.method === 'GET') {
        return sendJson(res, 200, {
          page: 1,
          page_size: 20,
          total: 1,
          items: [
            {
              id: 'upg_1',
              target_version: '0.72.1',
              status: 'succeeded',
              created_at: nowIso(-120_000),
              finished_at: nowIso(-60_000),
              items: [
                {
                  instance_id: 'ins_1',
                  instance_name: 'main-frps',
                  node_name: 'node-1',
                  kind: 'frps',
                  from_version: '0.72.1',
                  status: 'succeeded',
                },
              ],
            },
          ],
        })
      }

      if (p === '/api/v1/stats/traffic' && req.method === 'GET') {
        const effFrom = nowIso(-7 * 86_400_000)
        const effTo = nowIso()
        return sendJson(res, 200, {
          effective_from: effFrom,
          effective_to: effTo,
          granularity: 'day',
          saturated: true,
          total: { bytes_in: 1024, bytes_out: 2048 },
          points: [
            { at: effFrom, bytes_in: 1024, bytes_out: 2048, max_conns: 4 },
          ],
        })
      }

      if (p === '/api/v1/stats/top' && req.method === 'GET') {
        return sendJson(res, 200, {
          effective_from: nowIso(-7 * 86_400_000),
          effective_to: nowIso(),
          effective_bucket: 'day',
          saturated: true,
          items: [
            {
              id: 'tun_1',
              name: 'ssh-tunnel',
              deleted: false,
              bytes_in: 123456,
              bytes_out: 654321,
            },
          ],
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

    // 6. 独立历史页 409 node_offline 保留游标不失效；不连续显示「此处可能缺少日志」；422 游标失效保留已加载内容并提供「重新打开历史」
    await page.goto(`${baseUrl}/logs?instance_id=ins_hist_gap`, { waitUntil: 'domcontentloaded' })
    await page.getByText('hist-gap-newer').waitFor({ timeout: 3000 })
    await page.getByRole('button', { name: '查看历史' }).first().click()
    await page.getByRole('button', { name: '加载更早历史' }).click()
    await page.getByText('节点当前离线，已保留当前历史记录与游标').waitFor({ timeout: 3000 })
    assert.equal(await page.getByRole('button', { name: '重新打开历史' }).count(), 0)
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

    // 8. 告警管理：无原密钥编辑提 ""、Telegram 无清除勾选、测试后刷新展示 last_error、规则 source_status/停用确认/frps 目标
    await page.goto(`${baseUrl}/alerts?tab=channels`, { waitUntil: 'domcontentloaded' })
    await page.getByText('webhook-no-sec').waitFor({ timeout: 3000 })
    await page.locator('tr', { hasText: 'webhook-no-sec' }).getByRole('button', { name: '编辑' }).click()
    await page.getByPlaceholder(/输入新 URL/).fill('https://hooks.example.com/updated')
    await page.getByRole('button', { name: '保存修改' }).click()
    await page.waitForTimeout(150)
    const whPatch = state.channelPatches.find((x) => x.id === 'ch_wh_nosec')
    assert.deepEqual(whPatch?.body?.webhook, {
      url: 'https://hooks.example.com/updated',
      signing_secret: '',
    })

    await page.locator('tr', { hasText: 'smtp-no-pwd' }).getByRole('button', { name: '编辑' }).click()
    await page.getByPlaceholder('smtp.example.com').fill('smtp2.example.com')
    await page.getByRole('button', { name: '保存修改' }).click()
    await page.waitForTimeout(150)
    const smtpPatch = state.channelPatches.find((x) => x.id === 'ch_smtp_nopwd')
    assert.equal(smtpPatch?.body?.email?.password, '')

    await page.locator('tr', { hasText: 'tg-chan' }).getByRole('button', { name: '编辑' }).click()
    assert.equal(await page.getByText('清除').count(), 0)
    await page.getByRole('button', { name: '取消' }).click()

    await page.locator('tr', { hasText: 'smtp-no-pwd' }).getByRole('button', { name: '测试' }).click()
    await page.locator('tr', { hasText: 'smtp-no-pwd' }).getByText('SMTP auth timeout', { exact: true }).waitFor({ timeout: 3000 })

    await page.goto(`${baseUrl}/alerts?tab=rules`, { waitUntil: 'domcontentloaded' })
    await page.locator('tr', { hasText: 'node-offline-check' }).getByText('当前不会触发', { exact: true }).waitFor({ timeout: 3000 })
    await page.locator('tr', { hasText: 'node-offline-check' }).getByText('未配置可用节点，当前不会触发', { exact: true }).waitFor({ timeout: 3000 })
    await page.locator('tr', { hasText: 'node-offline-check' }).locator('.n-switch').click()
    await page.getByText(/静默结束/).waitFor({ timeout: 2000 })
    await page.getByRole('button', { name: '确认停用' }).click()
    await page.waitForTimeout(150)
    assert.equal(state.rulePatches[0]?.body?.enabled, false)

    await page.getByRole('button', { name: '新建规则' }).click()
    await page.locator('.n-modal .n-select').first().click()
    await page.getByText('实例停止或异常', { exact: true }).click()
    await page.getByText(/监控期望运行的 frps \/ frpc 实例以及未记录实例/).waitFor({ timeout: 2000 })
    await page.locator('.n-modal .n-select').first().click()
    await page.getByText('流量超过阈值', { exact: true }).click()
    await page.getByText(/节点、服务端（frps）或隧道/).waitFor({ timeout: 2000 })
    await page.locator('.n-modal .n-select').nth(2).click()
    await page.getByText(/服务端 \(frps\)：main-frps-svc/).waitFor({ timeout: 2000 })
    await page.getByRole('button', { name: '取消' }).click()

    // 9. 版本管理：cache_status/last_success_at/error_reason、partial_refresh 非成功提示、blocked 原因区分与同版本无需切换
    await page.goto(`${baseUrl}/releases`, { waitUntil: 'domcontentloaded' })
    await page.getByText('缓存已过期或需注意', { exact: true }).first().waitFor({ timeout: 3000 })
    await page.getByText(/上游仓库触发限流/).first().waitFor({ timeout: 3000 })
    await page.getByText(/低于最低支持版本/).first().waitFor({ timeout: 3000 })
    await page.getByText(/存在已知严重问题或校验异常/).first().waitFor({ timeout: 3000 })
    await page.getByRole('button', { name: '从官方仓库同步' }).click()
    await page.getByText(/仅部分版本同步成功/).first().waitFor({ timeout: 3000 })

    await page.locator('.n-tabs-tab', { hasText: '切换任务与进度' }).click()
    await page.getByText('当前已是目标版本，无需切换', { exact: true }).first().waitFor({ timeout: 3000 })

    // 10. 流量统计：粒度/范围不匹配提示、下限 (≥)、口径可展开详情
    await page.goto(`${baseUrl}/stats`, { waitUntil: 'domcontentloaded' })
    await page.getByText(/实际按「按天」粒度统计/).first().waitFor({ timeout: 3000 })
    await page.getByText(/所示数值为下限（≥）/).first().waitFor({ timeout: 3000 })
    await page.getByText(/≥ 1/).first().waitFor({ timeout: 3000 })
    await page.getByRole('button', { name: '查看详情' }).click()
    await page.getByText(/XTCP 隧道在两端之间直接打洞传输/).waitFor({ timeout: 2000 })

    // 11. 360px 移动端视口无横向溢出（覆盖 /logs、/alerts、/releases、/stats）
    await page.setViewportSize({ width: 360, height: 800 })
    for (const routePath of ['/logs?instance_id=ins_1', '/alerts?tab=channels', '/releases', '/stats']) {
      await page.goto(`${baseUrl}${routePath}`, { waitUntil: 'networkidle' })
      assert.equal(
        await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth),
        false,
        `360px horizontal overflow on ${routePath}`,
      )
    }
    await page.goto(`${baseUrl}/releases`, { waitUntil: 'networkidle' })
    await page.getByText(/低于最低支持版本/).first().waitFor({ timeout: 3000 })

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
      !e.includes('status of 409') &&
      !e.includes('status of 422'),
  )
  console.log('LOGS_BROWSER_TESTS_PASSED', JSON.stringify({ realErrors }))
  if (realErrors.length > 0) process.exitCode = 1
}

run().catch((err) => {
  console.error('LOGS_BROWSER_TESTS_FAILED:', err)
  process.exit(1)
})
