import assert from 'node:assert/strict'
import crypto from 'node:crypto'
import fs from 'node:fs'
import http from 'node:http'
import { createRequire } from 'node:module'
import os from 'node:os'
import path from 'node:path'

const requireFrom = process.env.PW_DIR
  ? path.join(process.env.PW_DIR, 'package.json')
  : import.meta.url
const { chromium } = createRequire(requireFrom)('playwright-core')

const DIST_DIR = process.env.DIST_DIR || '/work/web/dist'

const MIME_TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.ico': 'image/x-icon',
  '.woff2': 'font/woff2',
}

function parseMultipartFieldOrder(contentType, bodyBuffer) {
  const m = /boundary=([^\s;]+)/i.exec(contentType || '')
  assert.ok(m, `Missing multipart boundary in ${contentType}`)
  const boundary = m[1].replace(/^"|"$/g, '')
  const delimiter = `--${boundary}`
  const raw = bodyBuffer.toString('latin1')
  const parts = raw.split(delimiter).slice(1, -1)
  const fields = []
  for (const part of parts) {
    const headerEnd = part.indexOf('\r\n\r\n')
    if (headerEnd === -1) continue
    const headers = part.slice(0, headerEnd)
    let value = part.slice(headerEnd + 4)
    if (value.endsWith('\r\n')) value = value.slice(0, -2)
    const nameMatch = /name="([^"]+)"/.exec(headers)
    const fileMatch = /filename="([^"]*)"/.exec(headers)
    if (nameMatch) {
      fields.push({
        name: nameMatch[1],
        filename: fileMatch ? fileMatch[1] : null,
        value: fileMatch ? `<binary ${value.length} bytes>` : Buffer.from(value, 'latin1').toString('utf8'),
      })
    }
  }
  return fields
}

function json(res, status, data, reqId = `req_${Date.now()}_${Math.random().toString(16).slice(2, 8)}`) {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'X-Request-Id': reqId,
    'Cache-Control': 'no-store',
  })
  res.end(JSON.stringify(data))
}

function zfrpError(res, status, code, message, fields = []) {
  const reqId = `req_${Date.now()}_${Math.random().toString(16).slice(2, 8)}`
  return json(
    res,
    status,
    {
      error: {
        code,
        message,
        request_id: reqId,
        fields,
      },
    },
    reqId,
  )
}

function createInitialState() {
  return {
    totpEnabled: true,
    sessionValid: true,
    backupsForce401: false,
    backupsForce500: false,
    backupsDelayMs: 0,
    scheduleDelayMs: 0,
    settingsForce401: false,
    readyScript: [], // 'ready' | 'not_ready' | 'proxy_502'
    authScript: [], // 'valid' | 'zfrp_401' | 'proxy_json_401' | 'proxy_html_401' | 'proxy_502'
    restoreMode: 'ok',
    restorePostCount: 0,
    backupsGetCount: 0,
    lastBackupsPageQuery: '1',
    schedulePutCount: 0,
    recordedRestoreFieldOrders: [],
    wsConnections: 0,
    wsSockets: new Set(),
    backups: [
      {
        id: 'bak_01manual',
        file_name: 'zfrp-manual-01.zfrpbak',
        trigger: 'manual',
        status: 'succeeded',
        size_bytes: 2 * 1024 * 1024,
        sha256: 'abc123',
        app_version: '0.1.0',
        error: '',
        created_at: '2026-12-20T08:00:00Z',
        finished_at: '2026-12-20T08:00:05Z',
      },
    ],
    schedule: {
      enabled: true,
      time_of_day: '02:00',
      interval_days: 1,
      keep_count: 7,
      has_passphrase: true,
      last_run_at: '2026-12-22T02:00:04Z',
    },
  }
}

function sendWsJson(socket, data) {
  if (socket.destroyed) return
  const payload = Buffer.from(JSON.stringify(data))
  let header
  if (payload.length < 126) {
    header = Buffer.from([0x81, payload.length])
  } else {
    header = Buffer.alloc(4)
    header[0] = 0x81
    header[1] = 126
    header.writeUInt16BE(payload.length, 2)
  }
  socket.write(Buffer.concat([header, payload]))
}

function sendWsClose(socket, code) {
  if (socket.destroyed) return
  const buf = Buffer.alloc(4)
  buf[0] = 0x88
  buf[1] = 2
  buf.writeUInt16BE(code, 2)
  socket.write(buf)
  socket.end()
}

function startMockServer() {
  const state = createInitialState()

  const server = http.createServer((req, res) => {
    const url = new URL(req.url || '/', 'http://127.0.0.1')
    const pathname = url.pathname

    if (pathname === '/readyz') {
      const next = state.readyScript.length > 0 ? state.readyScript.shift() : 'ready'
      if (next === 'proxy_502') {
        res.writeHead(502, { 'Content-Type': 'text/html; charset=utf-8' })
        return res.end('<html><body>502 Bad Gateway</body></html>')
      }
      if (next === 'not_ready') {
        return zfrpError(res, 503, 'not_ready', '服务尚未就绪')
      }
      return json(res, 200, { status: 'ready' })
    }

    if (pathname === '/api/v1/auth/setup' && req.method === 'GET') {
      return json(res, 200, { initialized: true })
    }

    if (pathname === '/api/v1/auth/me' && req.method === 'GET') {
      const next = state.authScript.length > 0 ? state.authScript.shift() : (state.sessionValid ? 'valid' : 'zfrp_401')
      if (next === 'proxy_html_401') {
        res.writeHead(401, { 'Content-Type': 'text/html; charset=utf-8' })
        return res.end('<html><body>401 Authorization Required</body></html>')
      }
      if (next === 'proxy_json_401') {
        res.writeHead(401, { 'Content-Type': 'application/json; charset=utf-8' })
        return res.end(JSON.stringify({ error: { code: 'unauthorized', message: 'proxy', request_id: 'fake' } }))
      }
      if (next === 'proxy_502') {
        res.writeHead(502, { 'Content-Type': 'text/html; charset=utf-8' })
        return res.end('<html><body>502 Bad Gateway</body></html>')
      }
      if (next === 'zfrp_401') {
        return zfrpError(res, 401, 'unauthorized', '请先登录')
      }
      return json(res, 200, {
        username: 'admin',
        totp_enabled: state.totpEnabled,
        session_expires_at: '2026-12-31T23:59:59Z',
      })
    }

    if (pathname === '/api/v1/settings' && req.method === 'GET') {
      if (state.settingsForce401) {
        return zfrpError(res, 401, 'unauthorized', '会话已失效')
      }
      return json(res, 200, {
        public_url: '',
        timezone: 'Asia/Shanghai',
        frp_download_mirror: '',
        event_retention_days: 30,
        audit_retention_days: 90,
        hourly_stats_days: 30,
        daily_stats_days: 365,
      })
    }

    if (pathname === '/api/v1/backups' && req.method === 'GET') {
      state.backupsGetCount += 1
      const reqPage = Number(url.searchParams.get('page') || '1')
      state.lastBackupsPageQuery = String(reqPage)
      const respond = () => {
        if (state.backupsForce401) {
          return zfrpError(res, 401, 'unauthorized', '会话已失效')
        }
        if (state.backupsForce500) {
          return zfrpError(res, 500, 'internal_error', '模拟备份列表加载失败')
        }
        const pageSize = Number(url.searchParams.get('page_size') || '20')
        const start = (reqPage - 1) * pageSize
        return json(res, 200, {
          items: state.backups.slice(start, start + pageSize),
          page: reqPage,
          page_size: pageSize,
          total: state.backups.length,
        })
      }
      if (state.backupsDelayMs > 0) {
        setTimeout(respond, state.backupsDelayMs)
        return
      }
      return respond()
    }

    if (pathname === '/api/v1/backup-schedule' && req.method === 'GET') {
      const snapshot = { ...state.schedule }
      if (state.scheduleDelayMs > 0) {
        setTimeout(() => json(res, 200, snapshot), state.scheduleDelayMs)
        return
      }
      return json(res, 200, snapshot)
    }

    if (pathname === '/api/v1/backup-schedule' && req.method === 'PUT') {
      state.schedulePutCount += 1
      const chunks = []
      req.on('data', (c) => chunks.push(c))
      req.on('end', () => {
        const body = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}')
        state.schedule = {
          ...state.schedule,
          enabled: typeof body.enabled === 'boolean' ? body.enabled : state.schedule.enabled,
          time_of_day: body.time_of_day || state.schedule.time_of_day,
          interval_days: body.interval_days ?? state.schedule.interval_days,
          keep_count: body.keep_count ?? state.schedule.keep_count,
          has_passphrase: body.passphrase ? true : state.schedule.has_passphrase,
        }
        return json(res, 200, { ...state.schedule })
      })
      return
    }

    if (pathname === '/api/v1/backups/restore' && req.method === 'POST') {
      state.restorePostCount += 1
      const chunks = []
      let aborted = false
      req.on('aborted', () => {
        aborted = true
      })
      req.on('data', (c) => chunks.push(c))
      req.on('end', () => {
        if (aborted) return
        const buf = Buffer.concat(chunks)
        const fields = parseMultipartFieldOrder(req.headers['content-type'], buf)
        state.recordedRestoreFieldOrders.push(fields.map((f) => f.name))

        if (state.restoreMode === 'proxy_503') {
          res.writeHead(503, { 'Content-Type': 'text/html; charset=utf-8' })
          return res.end('<html>503 Service Unavailable</html>')
        }
        if (state.restoreMode === 'proxy_408') {
          res.writeHead(408, { 'Content-Type': 'text/html; charset=utf-8' })
          return res.end('<html>408 Request Timeout</html>')
        }
        if (state.restoreMode === 'proxy_html_502') {
          res.writeHead(502, { 'Content-Type': 'text/html; charset=utf-8' })
          return res.end('<html>502 Bad Gateway</html>')
        }
        if (state.restoreMode === 'proxy_json_401') {
          res.writeHead(401, { 'Content-Type': 'application/json; charset=utf-8' })
          return res.end(JSON.stringify({ error: { code: 'unauthorized', message: 'proxy auth' } }))
        }
        if (state.restoreMode === 'zfrp_401') {
          return zfrpError(res, 401, 'unauthorized', '请先登录')
        }
        if (state.restoreMode === 'zfrp_501') {
          return zfrpError(res, 501, 'not_implemented', '此功能尚未启用')
        }
        if (state.restoreMode === 'zfrp_503') {
          return zfrpError(res, 503, 'service_unavailable', '备份功能暂不可用，请稍后再试')
        }
        if (state.restoreMode === 'zfrp_422_invalid_backup') {
          return zfrpError(res, 422, 'invalid_backup', '备份口令错误')
        }
        if (state.restoreMode === 'hold_pending') {
          // 保持挂起，等待测试在客户端点击停止等待
          return
        }

        return json(res, 202, {
          message: '恢复会使当前会话失效。',
        })
      })
      return
    }

    const rel = pathname === '/' ? '/index.html' : pathname
    const filePath = path.join(DIST_DIR, rel)
    if (filePath.startsWith(DIST_DIR) && fs.existsSync(filePath) && fs.statSync(filePath).isFile()) {
      const ext = path.extname(filePath)
      res.writeHead(200, { 'Content-Type': MIME_TYPES[ext] || 'application/octet-stream' })
      return fs.createReadStream(filePath).pipe(res)
    }

    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
    fs.createReadStream(path.join(DIST_DIR, 'index.html')).pipe(res)
  })

  server.on('upgrade', (req, socket) => {
    if (!req.url?.startsWith('/api/v1/ws')) {
      socket.destroy()
      return
    }
    state.wsConnections += 1
    state.wsSockets.add(socket)
    const key = req.headers['sec-websocket-key']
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
    const payload = Buffer.from(JSON.stringify({ type: 'ready' }))
    const frame = Buffer.alloc(2 + payload.length)
    frame[0] = 0x81
    frame[1] = payload.length
    payload.copy(frame, 2)
    socket.write(frame)
    socket.on('data', (chunk) => {
      if (chunk.length >= 2 && (chunk[0] & 0x0f) === 0x08 && !socket.destroyed) {
        socket.end(Buffer.from([0x88, 0x00]))
      }
    })
    socket.on('close', () => state.wsSockets.delete(socket))
    socket.on('error', () => {})
  })

  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address()
      resolve({ server, state, baseUrl: `http://127.0.0.1:${addr.port}` })
    })
  })
}

async function checkNoHorizontalOverflow(page, label) {
  const dims = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }))
  assert.ok(
    dims.scrollWidth <= dims.innerWidth,
    `${label} overflow: scrollWidth=${dims.scrollWidth} > innerWidth=${dims.innerWidth}`,
  )
}

async function pressTabUntilFocused(page, predicate, maxTabs = 40) {
  for (let i = 0; i < maxTabs; i += 1) {
    await page.keyboard.press('Tab')
    if (await page.evaluate(predicate)) return true
  }
  return false
}

async function waitForCondition(predicate, timeoutMs = 2000, message = 'Condition timed out') {
  const deadline = Date.now() + timeoutMs
  while (Date.now() < deadline) {
    if (predicate()) return
    await new Promise((r) => setTimeout(r, 25))
  }
  assert.ok(predicate(), message)
}

async function prepareWizardToStep3(page, filePath) {
  await page.locator('input[type="file"]').setInputFiles(filePath)
  await page.getByRole('button', { name: /下一步：确认恢复影响/ }).click()
  await page.getByText('我已了解以上全部恢复影响，并确认继续操作').click()
  await page.getByRole('button', { name: /下一步：身份与备份口令/ }).click()
}

async function submitRestoreStep3To4(page) {
  await page.locator('#restore-admin-password').fill('AdminPass123!')
  await page.locator('#restore-totp-code').fill('123456')
  await page.locator('#restore-passphrase').fill('BackupPass123!')
  await page.getByRole('button', { name: /下一步：最终确认/ }).click()
  await page.locator('#restore-final-confirm').fill('确认恢复')
  await page.getByRole('button', { name: '开始恢复' }).click()
}

async function main() {
  assert.ok(fs.existsSync(path.join(DIST_DIR, 'index.html')), `Missing built dist at ${DIST_DIR}`)
  const { server, state, baseUrl } = await startMockServer()
  console.log(`Mock server listening at ${baseUrl}`)

  const browser = await chromium.launch({ headless: true })
  const consoleErrors = []
  const pageErrors = []

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'zfrp-backup-restore-'))
  const tmpBakPath = path.join(tmpDir, 'test-restore-suite.zfrpbak')
  fs.writeFileSync(tmpBakPath, Buffer.alloc(64 * 1024, 0x44))

  try {
    // ===== Part 1: 360px 宽度 + 纯键盘流程 + 规则 A/B/C/E/F 页面绑定测试 =====
    const context = await browser.newContext({ viewport: { width: 360, height: 800 } })
    const page = await context.newPage()

    page.on('console', (msg) => {
      if (msg.type() === 'error') {
        const text = msg.text()
        if (!text.includes('Failed to load resource') && !text.includes('WebSocket')) {
          consoleErrors.push(text)
        }
      }
    })
    page.on('pageerror', (err) => pageErrors.push(err.message))

    await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await page.getByRole('heading', { name: '备份与恢复' }).waitFor()
    await page.waitForFunction(() => true)
    await page.waitForTimeout(200)
    assert.ok(state.wsSockets.size >= 1, 'initial WS must connect on authenticated page')
    await checkNoHorizontalOverflow(page, '360px backups initial')

    // 1) 360px 宽度，纯键盘走完 4 步恢复流程，并验证上传结束后代理 503/408/HTML 502/JSON 401
    await page.locator('#backups-tab-list').focus()
    await page.keyboard.press('ArrowRight')
    await page.keyboard.press('ArrowRight')
    await page.locator('#backups-tab-restore[aria-selected="true"]').waitFor()
    await pressTabUntilFocused(page, () => document.activeElement?.textContent?.includes('选择备份文件') ?? false)
    await page.locator('input[type="file"]').setInputFiles(tmpBakPath)
    await pressTabUntilFocused(page, () => document.activeElement?.textContent?.includes('下一步：确认恢复影响') ?? false)
    await page.keyboard.press('Enter')
    await pressTabUntilFocused(page, () => document.activeElement?.closest('.n-checkbox') !== null)
    await page.keyboard.press('Space')
    await pressTabUntilFocused(page, () => document.activeElement?.textContent?.includes('下一步：身份与备份口令') ?? false)
    await page.keyboard.press('Enter')
    await page.locator('#restore-admin-password').focus()
    await page.keyboard.type('AdminPass123!')
    await page.locator('#restore-totp-code').focus()
    await page.keyboard.type('123456')
    await page.locator('#restore-passphrase').focus()
    await page.keyboard.type('BackupPass123!')
    const step3NextBtn = page.getByRole('button', { name: /下一步：最终确认/ })
    const btnOverflow = await step3NextBtn.evaluate((el) => {
      const content = el.querySelector('.n-button__content') || el
      return { scrollWidth: content.scrollWidth, clientWidth: content.clientWidth }
    })
    assert.ok(
      btnOverflow.scrollWidth <= btnOverflow.clientWidth + 1,
      `360px "下一步：最终确认" must not truncate: scrollWidth=${btnOverflow.scrollWidth} clientWidth=${btnOverflow.clientWidth}`,
    )
    await pressTabUntilFocused(page, () => document.activeElement?.textContent?.includes('下一步：最终确认') ?? false)
    await page.keyboard.press('Enter')
    await checkNoHorizontalOverflow(page, '360px keyboard step 4')

    for (const mode of ['proxy_503', 'proxy_408', 'proxy_html_502', 'proxy_json_401']) {
      state.restoreMode = mode
      if (mode === 'proxy_503') {
        await page.locator('#restore-final-confirm').focus()
        await page.keyboard.type('确认恢复')
        await page.keyboard.press('Enter')
      } else {
        await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
        await page.locator('#backups-tab-restore').click()
        await prepareWizardToStep3(page, tmpBakPath)
        await submitRestoreStep3To4(page)
      }
      await page.getByText('结果待确认：无法确定服务端是否已受理或执行恢复').waitFor()
      assert.ok(page.url().endsWith('/backups'), `${mode} must stay on /backups`)
      assert.equal(await page.getByRole('button', { name: /重试/ }).count(), 0, `${mode} must not offer direct retry`)
      await waitForCondition(
        () => state.wsSockets.size === 0,
        2000,
        `${mode}: WS must remain disconnected during outcome_uncertain`,
      )
    }
    console.log('✓ Case 1 & 6: 360px keyboard flow + post-upload proxy 503/408/HTML 502/JSON 401 passed')

    // 2) POST 返回可验证 ZFrp 401：断开 WS、不重连 WS、不自动跳转、只显示手动登录
    await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await page.waitForTimeout(200)
    assert.ok(state.wsSockets.size >= 1)
    const wsCountBefore401 = state.wsConnections
    await page.locator('#backups-tab-restore').click()
    await prepareWizardToStep3(page, tmpBakPath)
    state.restoreMode = 'zfrp_401'
    await submitRestoreStep3To4(page)
    await page.getByText('登录已过期', { exact: true }).waitFor()
    await page.waitForTimeout(300)
    assert.ok(page.url().endsWith('/backups'), 'verified 401 must NOT auto-redirect')
    assert.equal(state.wsSockets.size, 0, 'WS must be disconnected and NOT reconnected on POST 401')
    assert.equal(state.wsConnections, wsCountBefore401, 'must NOT open new WS after POST 401')
    assert.equal(await page.getByRole('button', { name: '前往登录页' }).count(), 1)
    console.log('✓ Case 3: Verified POST 401 -> no WS reconnect, no auto-redirect, manual login button shown')

    // 2B) 501 / 503 区分提示（不误导为磁盘空间不足）
    for (const [mode, expectedTitle] of [
      ['zfrp_501', '此功能尚未启用'],
      ['zfrp_503', '备份功能暂不可用'],
    ]) {
      await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
      await page.locator('#backups-tab-restore').click()
      await prepareWizardToStep3(page, tmpBakPath)
      state.restoreMode = mode
      await submitRestoreStep3To4(page)
      await page.getByText(expectedTitle, { exact: true }).first().waitFor()
      assert.equal(await page.getByText('服务器磁盘空间不足').count(), 0, `${mode} must not show disk space title`)
    }
    console.log('✓ Case 2B: Verified 501 and 503 distinct guidance')

    // 3) 明确 422 拒绝：释放暂停、重连 WS，且回到向导后清空确认文字、验证码与影响勾选
    await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await page.waitForTimeout(200)
    const wsCountBefore422 = state.wsConnections
    await page.locator('#backups-tab-restore').click()
    await prepareWizardToStep3(page, tmpBakPath)
    state.restoreMode = 'zfrp_422_invalid_backup'
    await submitRestoreStep3To4(page)
    await page.getByText('备份校验失败', { exact: true }).waitFor()
    await page.waitForTimeout(300)
    assert.ok(state.wsConnections > wsCountBefore422, 'WS must reconnect after definitive 422 rejection')

    // 回到向导并验证确认文字、验证码与影响勾选均已清空，不重新输入不能提交
    await page.getByRole('button', { name: '修改备份口令' }).click()
    assert.equal(await page.locator('#restore-totp-code').inputValue(), '', 'returning to wizard must clear totp_code')
    await page.locator('#restore-totp-code').fill('654321')
    await page.getByRole('button', { name: /下一步：最终确认/ }).click()
    assert.equal(await page.locator('#restore-final-confirm').inputValue(), '', 'returning to wizard must clear final confirm text')
    const submitBtnAfterReject = page.getByRole('button', { name: '开始恢复' })
    assert.equal(await submitBtnAfterReject.isDisabled(), true, 'submit must stay disabled until re-confirmed')
    await page.locator('#restore-final-confirm').fill('确认恢复')
    assert.equal(await submitBtnAfterReject.isDisabled(), true, 'submit must stay disabled without re-checking impact ack')
    await page.getByText('我已重新确认恢复影响').click()
    assert.equal(await submitBtnAfterReject.isDisabled(), false, 'submit enables only after re-checking impact and typing confirmation')
    console.log('✓ WS reconnected & wizard confirmations cleared after definitive 422 rejection')

    // 4) 失去 202，核实时旧登录有效 -> 无返回向导入口，切标签来回仍是待确认，POST 总数保持 1，WS 4401 与后台 401 均不跳转，离开后正常跳登录
    await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await page.waitForTimeout(200)
    const postCountBeforeNo202 = state.restorePostCount
    await page.locator('#backups-tab-restore').click()
    await prepareWizardToStep3(page, tmpBakPath)
    state.restoreMode = 'hold_pending'
    await submitRestoreStep3To4(page)
    await page.getByRole('button', { name: '停止等待响应' }).waitFor()
    await waitForCondition(
      () => state.wsSockets.size === 0,
      2000,
      'WS must be disconnected when restore starts',
    )
    await page.getByRole('button', { name: '停止等待响应' }).click()
    await page.getByText('结果待确认：无法确定服务端是否已受理或执行恢复').waitFor()

    // 失去 202 核实：旧登录暂时仍有效 (200) -> 提示无法确认，无「返回恢复向导」，保留「核实面板状态」与「手动前往登录页」
    state.readyScript = ['ready']
    state.authScript = ['valid']
    const wsCountBeforeUnverified = state.wsConnections
    await page.getByRole('button', { name: '核实面板状态' }).click()
    await page.getByText('无法确认恢复是否执行', { exact: true }).waitFor()
    assert.equal(await page.getByRole('button', { name: '返回恢复向导' }).count(), 0, 'connected_unverified must NOT offer return-to-wizard')
    assert.equal(await page.getByRole('button', { name: '核实面板状态' }).count(), 1)
    assert.equal(await page.getByRole('button', { name: '手动前往登录页' }).count(), 1)
    const unverifiedCardText = await page.locator('.status-card').textContent()
    assert.ok(
      !unverifiedCardText?.includes('列表数据已变为备份文件中的数据'),
      'connected_unverified must NOT claim list data changed proves restore',
    )
    assert.ok(
      unverifiedCardText?.includes('restore-pending') && unverifiedCardText?.includes('不能证明恢复已执行'),
      'connected_unverified must explain pre_restore and restore-pending verification rule',
    )
    await page.waitForTimeout(250)
    assert.ok(state.wsConnections > wsCountBeforeUnverified, 'WS may reconnect when session is momentarily valid in unverified state')

    // 待确认期间服务器新增 pre_restore 备份，点击「前往备份列表核实」必须触发重新加载并直接看到新备份；
    // 若列表加载失败，则明确提示「列表可能不是最新」
    const newPreRestoreName = 'zfrp-pre-restore-uncertain.zfrpbak'
    state.backups.unshift({
      id: 'bak_pre_restore_new',
      file_name: newPreRestoreName,
      trigger: 'pre_restore',
      status: 'succeeded',
      size_bytes: 1024 * 1024,
      sha256: 'def456',
      app_version: '0.1.0',
      error: '',
      created_at: '2026-12-26T08:05:00Z',
      finished_at: '2026-12-26T08:05:04Z',
    })
    const backupsGetsBeforeSwitch = state.backupsGetCount
    state.backupsDelayMs = 200
    await page.getByRole('button', { name: '前往备份列表核实' }).click()
    await page.getByText('恢复结果待确认', { exact: true }).waitFor()
    await page.getByText('列表可能不是最新', { exact: true }).waitFor()
    state.backupsDelayMs = 0
    await page.getByText(newPreRestoreName).waitFor()
    await page.waitForFunction(() => !document.body.textContent?.includes('列表可能不是最新'))
    assert.ok(state.backupsGetCount > backupsGetsBeforeSwitch, 'switching from restore to list must reload /backups')
    assert.equal(state.lastBackupsPageQuery, '1', 'switching from restore to list must reset to page 1')

    // 普通手动刷新延迟期间不闪烁显示「列表可能不是最新」
    state.backupsDelayMs = 200
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    await page.waitForTimeout(60)
    assert.equal(await page.getByText('列表可能不是最新', { exact: true }).count(), 0, 'normal refresh must not flash stale banner')
    state.backupsDelayMs = 0
    await page.waitForTimeout(220)

    // 列表加载失败时，必须显示「列表可能不是最新」
    state.backupsForce500 = true
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    await page.getByText('列表可能不是最新', { exact: true }).waitFor()
    state.backupsForce500 = false
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    await page.waitForFunction(() => !document.body.textContent?.includes('列表可能不是最新'))
    assert.equal(await page.getByText('列表可能不是最新', { exact: true }).count(), 0, 'stale warning clears after successful reload')

    await page.getByRole('button', { name: '返回恢复状态' }).click()
    await page.getByText('无法确认恢复是否执行', { exact: true }).waitFor()
    await page.getByRole('button', { name: '前往备份列表核实' }).click()
    await page.getByText('恢复结果待确认', { exact: true }).waitFor()
    assert.equal(state.restorePostCount, postCountBeforeNo202 + 1, 'POST count must remain 1 across uncertain flow')

    // 触发 WS 4401 关闭以及列表刷新后台请求 401（去除 main.ts 暂停判断会导致此处立即跳到 /login）
    state.authScript = ['zfrp_401']
    for (const sock of [...state.wsSockets]) {
      sendWsClose(sock, 4401)
    }
    state.backupsForce401 = true
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    await page.waitForTimeout(400)
    assert.ok(page.url().endsWith('/backups'), 'WS 4401 and background 401 MUST NOT redirect while on uncertain /backups')
    await page.getByText('恢复结果待确认', { exact: true }).waitFor()
    assert.equal(state.restorePostCount, postCountBeforeNo202 + 1, 'POST count must remain 1 after 401s')

    // 真正离开备份页面到「设置」后，释放句柄，其他页面的真实 401 正常跳回 /login
    state.backupsForce401 = false
    state.settingsForce401 = true
    await page.getByRole('button', { name: '打开导航菜单' }).click()
    await page.getByRole('link', { name: '设置' }).click()
    await page.waitForURL((u) => u.pathname === '/login', { waitUntil: 'commit', timeout: 10000 })
    await page.getByRole('heading', { name: '登录 ZFrp' }).waitFor()
    state.settingsForce401 = false
    console.log('✓ Case 2: No-202 uncertain keeps suspension across tabs & blocks WS/background 401; leaving page restores normal 401 redirect')

    // 5) 202 后先出现代理 502 而旧进程仍在 (200) -> 继续探测 -> 随后 ZFrp 401 -> 提示并手动点击去登录
    state.authScript = []
    state.readyScript = []
    await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await page.locator('#backups-tab-restore').click()
    await prepareWizardToStep3(page, tmpBakPath)
    state.restoreMode = 'ok'
    state.readyScript = ['proxy_502', 'ready', 'ready']
    state.authScript = ['valid', 'zfrp_401']
    await submitRestoreStep3To4(page)
    await page.getByText('面板已连通，旧登录已失效，请重新登录并核对数据').waitFor({ timeout: 15000 })
    assert.ok(page.url().endsWith('/backups'), 'recovered must wait for user click instead of auto-redirect')
    await page.getByRole('button', { name: '前往登录页' }).click()
    await page.waitForURL((u) => u.pathname === '/login', { waitUntil: 'commit', timeout: 10000 })
    await page.getByRole('heading', { name: '登录 ZFrp' }).waitFor()
    console.log('✓ Case 4: 202 -> proxy 502 -> old session 200 -> ZFrp 401 -> manual login redirect passed')

    // 6) 定时备份表单未保存修改（含口令与仅填确认口令）在 WS 重连和 resync 时不得被覆盖
    state.authScript = []
    state.readyScript = []
    state.sessionValid = true
    await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await page.waitForTimeout(200)
    await page.locator('#backups-tab-schedule').click()
    await page.locator('#schedule-time-of-day').waitFor()
    assert.equal(await page.locator('#schedule-time-of-day').inputValue(), '02:00')

    // 6A: 修改保留份数并输入定时口令 -> 服务端配置更新并推送 resync + 断线重连
    await page.locator('#schedule-keep-count').fill('5')
    await page.locator('#schedule-keep-count').press('Enter')
    await page.locator('#schedule-passphrase').fill('MyDirtySchedulePass123!')
    state.schedule = {
      ...state.schedule,
      time_of_day: '04:30',
      keep_count: 12,
    }
    for (const sock of [...state.wsSockets]) {
      sendWsJson(sock, { type: 'resync' })
    }
    await page.getByText('服务器上的设置可能已更新', { exact: true }).waitFor()
    assert.equal(await page.locator('#schedule-keep-count').inputValue(), '5', 'resync must preserve modified keep_count')
    assert.equal(await page.locator('#schedule-passphrase').inputValue(), 'MyDirtySchedulePass123!', 'resync must preserve unsaved passphrase')
    assert.equal(await page.locator('#schedule-time-of-day').inputValue(), '02:00', 'resync must not overwrite untouched fields while form is dirty')

    // 再模拟一次 WS 断线重连 (ready -> wasReconnect -> onResync)，输入依然保留
    const prevWsConnCount = state.wsConnections
    for (const sock of [...state.wsSockets]) {
      sendWsClose(sock, 1012)
    }
    await waitForCondition(() => state.wsConnections > prevWsConnCount, 3000, 'WS must reconnect after 1012 close')
    await page.waitForTimeout(250)
    assert.equal(await page.locator('#schedule-keep-count').inputValue(), '5', 'WS reconnect must preserve modified keep_count')
    assert.equal(await page.locator('#schedule-passphrase').inputValue(), 'MyDirtySchedulePass123!', 'WS reconnect must preserve passphrase')

    // 点击「放弃修改并重新加载」后应加载服务器最新设置并清除提示
    await page.getByRole('button', { name: '放弃修改并重新加载' }).click()
    await page.waitForFunction(() => {
      const el = document.querySelector('#schedule-time-of-day')
      return el && el.value === '04:30'
    })
    assert.equal(await page.locator('#schedule-keep-count').inputValue(), '12')
    assert.equal(await page.locator('#schedule-passphrase').inputValue(), '')
    assert.equal(await page.getByText('服务器上的设置可能已更新', { exact: true }).count(), 0)

    // 6B: 仅填写确认口令时，resync 也不得覆盖表单，需提示并提供放弃重载按钮
    await page.locator('#schedule-passphrase-confirm').fill('OnlyConfirmPass123!')
    state.schedule = {
      ...state.schedule,
      time_of_day: '05:15',
    }
    for (const sock of [...state.wsSockets]) {
      sendWsJson(sock, { type: 'resync' })
    }
    await page.getByText('服务器上的设置可能已更新', { exact: true }).waitFor()
    assert.equal(
      await page.locator('#schedule-passphrase-confirm').inputValue(),
      'OnlyConfirmPass123!',
      'resync must preserve confirm_passphrase when only confirm_passphrase is filled',
    )
    await page.getByRole('button', { name: '放弃修改并重新加载' }).click()
    await page.waitForFunction(() => {
      const el = document.querySelector('#schedule-time-of-day')
      return el && el.value === '05:15'
    })
    assert.equal(await page.locator('#schedule-passphrase-confirm').inputValue(), '')

    // 6C: 无未保存修改时，resync 照常刷新为服务器最新设置
    state.schedule = {
      ...state.schedule,
      time_of_day: '06:00',
    }
    for (const sock of [...state.wsSockets]) {
      sendWsJson(sock, { type: 'resync' })
    }
    await page.waitForFunction(() => {
      const el = document.querySelector('#schedule-time-of-day')
      return el && el.value === '06:00'
    })
    assert.equal(await page.getByText('服务器上的设置可能已更新', { exact: true }).count(), 0)

    // 6D (第一优先): 只填确认口令、未填新口令，同时修改时间 -> 不允许保存，口令框下提示「请先填写新口令」
    const putsBeforeBlockedSave = state.schedulePutCount
    await page.locator('#schedule-time-of-day').fill('06:15')
    await page.locator('#schedule-passphrase-confirm').fill('OnlyConfirmNoNew123!')
    await page.getByText('请先填写新口令', { exact: true }).waitFor()
    await page.getByRole('button', { name: '保存定时设置' }).click()
    await page.waitForTimeout(150)
    assert.equal(state.schedulePutCount, putsBeforeBlockedSave, 'must NOT send PUT /backup-schedule when only confirm_passphrase is filled')
    await page.getByText('请先填写新口令', { exact: true }).waitFor()
    await page.getByText('两次输入的定时备份口令不一致', { exact: true }).waitFor()
    assert.equal(await page.locator('#schedule-passphrase-confirm').inputValue(), 'OnlyConfirmNoNew123!')
    await page.getByRole('button', { name: '还原修改' }).click()

    // 6E (建议 6): 慢刷新在保存之前发出，保存后较晚返回的旧数据不得覆盖新保存的值
    state.scheduleDelayMs = 500
    for (const sock of [...state.wsSockets]) {
      sendWsJson(sock, { type: 'resync' })
    }
    await page.waitForTimeout(80)
    await page.evaluate(() => {
      // 确保保存期间即使有慢 GET 在途也不会在保存完成后被旧值回盖
    })
    await page.locator('#schedule-time-of-day').fill('09:09', { force: true })
    await page.getByRole('button', { name: '保存定时设置' }).click({ force: true })
    await page.waitForFunction(() => {
      const el = document.querySelector('#schedule-time-of-day')
      return el && el.value === '09:09'
    })
    await page.waitForTimeout(650)
    state.scheduleDelayMs = 0
    assert.equal(await page.locator('#schedule-time-of-day').inputValue(), '09:09', 'stale slow refresh before save must NOT overwrite newly saved schedule')
    console.log('✓ Case 6 (Schedule dirty protection & confirm-passphrase validation & stale refresh guard) passed')

    await context.close()

    // ===== Part 2: 注入时钟验证「14m 上传 + 10m 处理不中断」与「处理超过 20m 进入待确认」 =====
    const clockCtx = await browser.newContext({ viewport: { width: 1280, height: 800 } })
    const clockPage = await clockCtx.newPage()
    await clockPage.clock.install()
    state.authScript = []
    state.sessionValid = true

    await clockPage.addInitScript(() => {
      const OrigXHR = window.XMLHttpRequest
      window.__mockRestoreXhr = null
      window.__mockThrowOnSend = false
      window.XMLHttpRequest = function MockableXHR() {
        const real = new OrigXHR()
        let url = ''
        const fakeUpload = { onprogress: null, onload: null }
        const wrapper = {
          withCredentials: true,
          status: 0,
          responseText: '',
          upload: fakeUpload,
          onload: null,
          onerror: null,
          onabort: null,
          open(m, u, async) {
            url = u
            if (!u.includes('/api/v1/backups/restore')) {
              return real.open(m, u, async)
            }
          },
          getResponseHeader(name) {
            if (name.toLowerCase() === 'content-type') return 'application/json'
            if (name.toLowerCase() === 'x-request-id') return 'req_clock_202'
            return null
          },
          send(body) {
            if (!url.includes('/api/v1/backups/restore')) {
              return real.send(body)
            }
            if (window.__mockThrowOnSend) {
              throw new Error('sync send failure')
            }
            window.__mockRestoreXhr = wrapper
          },
          abort() {
            if (!url.includes('/api/v1/backups/restore')) {
              return real.abort()
            }
            wrapper.onabort?.()
          },
        }
        return wrapper
      }
    })

    // 5A. 上传 14 分钟 + 处理 10 分钟（共 24 分钟）不被客户端中断
    await clockPage.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await clockPage.locator('#backups-tab-restore').click()
    await prepareWizardToStep3(clockPage, tmpBakPath)
    await submitRestoreStep3To4(clockPage)

    await clockPage.clock.fastForward(14 * 60 * 1000)
    await clockPage.getByText('正在传输备份文件…').waitFor()
    assert.equal(await clockPage.getByText('结果待确认').count(), 0)

    await clockPage.evaluate(() => {
      const xhr = window.__mockRestoreXhr
      xhr.upload.onprogress?.({ lengthComputable: true, loaded: 65536, total: 65536 })
      xhr.upload.onload?.()
    })
    await clockPage.getByText('已传完，正在等待服务器校验与处理…').waitFor()

    await clockPage.clock.fastForward(10 * 60 * 1000)
    await clockPage.getByText('已传完，正在等待服务器校验与处理…').waitFor()
    assert.equal(await clockPage.getByText('结果待确认').count(), 0)

    state.readyScript = ['ready']
    state.authScript = ['zfrp_401']
    await clockPage.evaluate(() => {
      const xhr = window.__mockRestoreXhr
      xhr.status = 202
      xhr.responseText = JSON.stringify({ message: '恢复已受理' })
      xhr.onload?.()
    })
    await clockPage.clock.runFor(500)
    await clockPage.getByText('面板已连通，旧登录已失效，请重新登录并核对数据').waitFor({ timeout: 10000 })

    // 5B. 上传 1 分钟后，服务端处理超过 20 分钟 -> 客户端中止并进入待确认
    await clockPage.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await clockPage.locator('#backups-tab-restore').click()
    await prepareWizardToStep3(clockPage, tmpBakPath)
    await submitRestoreStep3To4(clockPage)

    await clockPage.clock.fastForward(60 * 1000)
    await clockPage.evaluate(() => {
      const xhr = window.__mockRestoreXhr
      xhr.upload.onprogress?.({ lengthComputable: true, loaded: 65536, total: 65536 })
      xhr.upload.onload?.()
    })
    await clockPage.getByText('已传完，正在等待服务器校验与处理…').waitFor()

    await clockPage.clock.fastForward(20 * 60 * 1000 + 1000)
    await clockPage.getByText('结果待确认：无法确定服务端是否已受理或执行恢复').waitFor()
    await clockPage.getByText(/等待服务端校验与安全备份处理已超过 20 分钟上限/).waitFor()
    console.log('✓ Case 5: Injected clock 14m+10m succeeds & >20m post-upload enters outcome_uncertain')

    // 5C. xhr.send() 同步抛错：立即清理计时器、进入待确认，推进时钟不发生二次中止且无未捕获异常
    await clockPage.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
    await clockPage.locator('#backups-tab-restore').click()
    await prepareWizardToStep3(clockPage, tmpBakPath)
    await clockPage.evaluate(() => {
      window.__mockThrowOnSend = true
    })
    await submitRestoreStep3To4(clockPage)
    await clockPage.getByText('结果待确认：无法确定服务端是否已受理或执行恢复').waitFor()
    await clockPage.getByText(/发送恢复请求失败：sync send failure/).waitFor()
    await clockPage.clock.fastForward(21 * 60 * 1000)
    await clockPage.getByText('结果待确认：无法确定服务端是否已受理或执行恢复').waitFor()
    console.log('✓ Case 5C: Synchronous xhr.send() throw clears timers & stays outcome_uncertain')

    await clockCtx.close()

    assert.deepEqual(pageErrors, [], `Uncaught page errors: ${pageErrors.join('; ')}`)
    assert.deepEqual(consoleErrors, [], `Console errors: ${consoleErrors.join('; ')}`)
    console.log('ALL COMMITTED BACKUP-RESTORE PLAYWRIGHT TESTS PASSED!')
  } finally {
    await browser.close()
    server.close()
    fs.rmSync(tmpDir, { recursive: true, force: true })
  }
}

main().catch((err) => {
  console.error(err)
  process.exit(1)
})
