const assert = require('node:assert/strict')
const fs = require('node:fs')
const http = require('node:http')
const { chromium } = require('playwright')

const url = process.env.ZFRP_IP_TEST_URL
const path = '/work'
const user = 'ip-smoke'
const password = require('node:crypto').randomBytes(16).toString('hex')
const api = '/api/v1'

function crossOriginWebSocket(cookie) {
  return new Promise((resolve, reject) => {
    const req = http.get(url + api + '/ws', { timeout: 8000, headers: {
      Origin: 'http://foreign.example.invalid', Cookie: cookie, Connection: 'Upgrade', Upgrade: 'websocket',
      'Sec-WebSocket-Version': '13', 'Sec-WebSocket-Key': 'dGhlIHNhbXBsZSBub25jZQ==',
    } }, res => { res.resume(); resolve(res.statusCode) })
    req.on('upgrade', (_res, socket) => { socket.destroy(); resolve(101) })
    req.on('error', reject)
    req.on('timeout', () => req.destroy(new Error('cross-Origin WebSocket timed out')))
  })
}

async function main() {
  const browser = await chromium.launch({ args: ['--no-sandbox'] })
  try {
    const context = await browser.newContext({ baseURL: url, viewport: { width: 1440, height: 1000 } })
    const page = await context.newPage()
    page.setDefaultTimeout(15000)
    const errors = []
    const frames = []
    let unauthenticated = true
    page.on('pageerror', err => errors.push(err.message))
    page.on('console', msg => {
      if (msg.type() !== 'error') return
      const source = msg.location().url
      // The SPA probes /auth/me on its public routes; an unauthenticated 401 there is expected.
      if (unauthenticated && source === url + api + '/auth/me' && /status of 401\b/.test(msg.text())) return
      errors.push({ message: msg.text(), source: source.split('?')[0] })
    })
    page.on('websocket', ws => {
      if (!ws.url().endsWith('/api/v1/ws')) return
      ws.on('framereceived', ({ payload }) => { try { frames.push(JSON.parse(payload)) } catch {} })
    })
    const request = (method, route, action) => Promise.all([
      page.waitForResponse(res => new URL(res.url()).pathname === api + route && res.request().method() === method), action(),
    ]).then(([res]) => res)
    const me = async () => assert.equal((await context.request.get(api + '/auth/me')).status(), 200)
    await page.goto('/')
    assert.deepEqual(await page.evaluate(() => [isSecureContext, typeof navigator.clipboard]), [false, 'undefined'])
    await page.getByPlaceholder('输入启动日志中的初始化码').fill(fs.readFileSync(`${path}/setup`, 'utf8').trim())
    await page.getByPlaceholder('例如 admin').fill(user)
    await page.locator('#setup-password').fill(password)
    await page.getByPlaceholder('再次输入密码').fill(password)
    assert.equal((await request('POST', '/auth/setup', () => page.getByRole('button', { name: '创建管理员并进入面板' }).click())).status(), 201)
    await page.waitForURL(u => !u.pathname.includes('setup'))
    unauthenticated = false
    assert((await context.cookies()).some(c => c.httpOnly && !c.secure), 'no non-Secure HttpOnly session cookie')
    await page.reload()
    await page.getByRole('button', { name: `管理员菜单 ${user}` }).waitFor()
    await me()
    await page.goto('/settings')
    const days = page.locator('#settings-event-days')
    await days.fill('31')
    await days.press('Tab')
    const save = page.getByRole('button', { name: '保存设置' })
    await save.click()
    await page.getByText('全局设置已保存', { exact: true }).waitFor()
    await page.reload()
    assert.equal(await days.inputValue(), '31')
    await page.getByRole('button', { name: `管理员菜单 ${user}` }).click()
    unauthenticated = true
    await page.getByText('退出登录', { exact: true }).click()
    await page.waitForURL('**/login**')
    assert.equal((await context.request.get(api + '/auth/me')).status(), 401)
    await page.getByPlaceholder('输入管理员用户名').fill(user)
    await page.getByPlaceholder('输入管理员密码').fill(password)
    assert.equal((await request('POST', '/auth/login', () => page.getByRole('button', { name: '登录', exact: true }).click())).status(), 200)
    unauthenticated = false
    await me()
    await page.goto('/devices')
    await page.getByRole('button', { name: '创建注册码', exact: true }).first().click()
    const dialog = page.getByRole('dialog')
    await dialog.getByPlaceholder('例如：香港公网机 / 公司 NAS').fill('ip-fixture')
    await dialog.getByRole('checkbox', { name: /允许通过 HTTP/ }).click()
    const enrollment = await request('POST', '/enrollments', () => dialog.getByRole('button', { name: '生成注册码与安装命令' }).click())
    assert.equal(enrollment.status(), 201)
    const material = await enrollment.json()
    assert(material.install_command.includes(url + '/api/v1/agent/install.sh') && material.install_command.includes('--allow-insecure'))
    assert(material.compose.includes(`ZFRP_PANEL_URL: "${url}"`) && material.compose.includes('ZFRP_ALLOW_INSECURE: "true"'))
    await dialog.getByRole('button', { name: '复制安装命令' }).click()
    await dialog.evaluate(el => { const input = document.createElement('textarea'); input.id = 'paste-probe'; el.append(input) })
    const paste = dialog.locator('#paste-probe')
    await paste.focus()
    await page.keyboard.press('Control+V')
    assert.equal(await paste.inputValue(), material.install_command, 'the actual clipboard fallback did not paste the command')
    const forbidden = await context.request.post(api + '/auth/logout', { headers: { Origin: 'http://foreign.example.invalid' } })
    assert.equal(forbidden.status(), 403)
    const cookie = (await context.cookies()).map(c => `${c.name}=${c.value}`).join('; ')
    assert.equal(await crossOriginWebSocket(cookie), 403)
    await me()
    await dialog.getByRole('button', { name: '我已复制，关闭' }).click()
    assert(frames.some(frame => frame.type === 'ready'), 'browser WebSocket did not become ready')
    const begin = frames.length
    fs.writeFileSync(`${path}/agent.tmp`, material.compose, { mode: 0o600 })
    fs.renameSync(`${path}/agent.tmp`, `${path}/docker-compose.agent.yml`)
    const deadline = Date.now() + 60_000
    let node
    while (Date.now() < deadline) {
      const res = await context.request.get(api + '/nodes')
      assert.equal(res.status(), 200)
      node = (await res.json()).items.find(n => n.name === 'ip-fixture' && n.online)
      if (node && frames.slice(begin).some(f => f.type === 'event' && f.topic === 'node.changed' && f.entity_id === node.id)) break
      await new Promise(resolve => setTimeout(resolve, 500))
    }
    assert(node && frames.slice(begin).some(f => f.type === 'event' && f.topic === 'node.changed' && f.entity_id === node.id), 'device did not go online via real-time WebSocket')
    assert.deepEqual(errors, [], 'browser console or page errors')
    console.log('PASS: non-loopback HTTP browser initialization, login/refresh/settings/logout/re-login, clipboard paste, WebSocket node event and cross-origin rejection')
  } finally {
    await browser.close()
  }
}

main().catch(err => { console.error(err.message); process.exitCode = 1 })
