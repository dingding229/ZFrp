import assert from 'node:assert/strict'
import fs from 'node:fs/promises'
import http from 'node:http'
import { createRequire } from 'node:module'
import path from 'node:path'

const require = createRequire(process.env.PW_DIR ? path.join(process.env.PW_DIR, 'package.json') : import.meta.url)
const { chromium, expect } = require('@playwright/test')
const AxeBuilder = require('@axe-core/playwright').default
const dist = path.resolve(process.env.DIST_DIR || 'web/dist')
const screenshots = process.env.SCREENSHOT_DIR
const mime = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml' }
const server = http.createServer(async (req, res) => {
  const { pathname } = new URL(req.url, 'http://localhost')
  const file = pathname.startsWith('/assets/') ? pathname.slice(1) : 'index.html'
  try {
    const data = await fs.readFile(path.join(dist, file))
    res.writeHead(200, { 'Content-Type': mime[path.extname(file)] || 'application/octet-stream' })
    res.end(data)
  } catch {
    res.writeHead(404).end()
  }
})
await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve))
const baseUrl = `http://127.0.0.1:${server.address().port}`
const now = () => new Date().toISOString()
const list = (...items) => ({ items, total: items.length, page: 1, page_size: 20 })
const browser = await chromium.launch()

async function fixture(context, nodeInList) {
  let online = true
  const createdAt = now()
  const timestamps = { created_at: createdAt, updated_at: createdAt }
  const sync = { status: 'applying', stage: 'downloading', stage_at: now(), applied_revision: 2, latest_revision: 3 }
  const node = () => ({ id: 'node-1', name: '测试设备', role: 'hybrid', online, credential_status: 'active', capabilities: [], last_seen_at: now() })
  const instance = (kind) => ({ id: kind, name: `测试 ${kind}`, kind, node_id: 'node-1', node_name: node().name, state: online ? 'running' : 'unknown', desired_state: 'running', version: '0.62.0', desired_version: '0.62.0', sync, deleting: false })
  const frps = () => ({ id: 'frps', node_id: 'node-1', name: '测试 frps', public_host: 'example.com', bind_addr: '0.0.0.0', bind_port: 7000, subdomain_host: '', allow_ports: [], options: {}, instance: instance('frps'), frpc_count: 1, tunnel_count: 1, ...timestamps })
  const frpc = () => ({ id: 'frpc', node_id: 'node-1', name: '测试 frpc', frps_id: 'frps', frps_name: frps().name, transport_protocol: 'tcp', tunnel_count: 1, options: {}, instance: instance('frpc'), ...timestamps })
  const tunnel = () => ({ id: 'tunnel', name: '测试隧道', type: 'stcp', enabled: true, status: online ? 'waiting' : 'offline', node_id: 'node-1', node_name: node().name, frpc_id: 'frpc', frpc_name: frpc().name, frps_id: 'frps', frps_name: frps().name, local_ip: '127.0.0.1', local_port: 80, access_addresses: [], secrets_set: [], updated_at: now(), sync })
  const visitor = () => ({ id: 'visitor', name: '测试访问端', tunnel_id: 'tunnel', tunnel_name: tunnel().name, node_id: 'node-1', node_name: node().name, bind_addr: '127.0.0.1', bind_port: 6000, enabled: true, sync })
  const endpoints = {
    '/auth/setup': () => ({ initialized: true }), '/auth/me': () => ({ username: 'admin', totp_enabled: false }),
    '/nodes': () => nodeInList ? list(node()) : list(), '/nodes/node-1': node,
    '/frps': () => list(frps()), '/frpc': () => list(frpc()), '/frpc/frpc': frpc,
    '/tunnels': () => list(tunnel()), '/tunnels/tunnel': tunnel, '/visitors': () => list(visitor()),
    '/settings': () => ({ timezone: 'UTC', frp_download_mirror: '' }),
  }
  await context.route('**/api/v1/**', (route) => {
    const name = new URL(route.request().url()).pathname.slice('/api/v1'.length)
    return route.fulfill({ json: endpoints[name]?.() ?? list() })
  })
  let socket
  let topics = new Set()
  await context.routeWebSocket('**/api/v1/ws', (ws) => {
    socket = ws
    topics = new Set()
    ws.onMessage((message) => {
      const frame = JSON.parse(message)
      if (frame.type === 'subscribe') {
        for (const topic of frame.topics ?? [frame.topic]) {
          topics.add(topic)
          ws.send(JSON.stringify({ type: 'subscribed', topic, request_id: frame.request_id }))
        }
      }
    })
    ws.send(JSON.stringify({ type: 'ready' }))
  })
  return async (stage, isOnline = true, secondsAgo = 0) => {
    sync.stage = stage
    sync.stage_at = stage ? new Date(Date.now() - secondsAgo * 1000).toISOString() : undefined
    online = isOnline
    await expect.poll(() => topics.has('instance.changed') && topics.has('node.changed')).toBe(true)
    for (const [topic, entity_id] of [['instance.changed', 'frpc'], ['node.changed', 'node-1']]) {
      socket.send(JSON.stringify({ type: 'event', topic, entity_id, at: now() }))
    }
  }
}

async function checkMissingNodeRefresh() {
  const context = await browser.newContext({ viewport: { width: 360, height: 780 } })
  const advance = await fixture(context, false)
  const page = await context.newPage()
  const lookups = []
  const failedRequests = []
  page.on('requestfailed', (request) => {
    if (request.url().endsWith('/api/v1/nodes/node-1')) failedRequests.push(request.failure()?.errorText)
  })
  await page.route('**/api/v1/nodes/node-1', async (route) => {
    const response = await new Promise((resolve) => lookups.push(resolve))
    await route.fulfill(response)
  })
  try {
    await page.goto(`${baseUrl}/devices?tab=frpc`)
    await expect.poll(() => lookups.length).toBe(1)
    // 每次都等待页面收到新列表，确保不是上游事件防抖替代了查节点去重。
    for (const [stage, label] of [
      ['verifying', '正在校验'],
      ['switching', '正在切换'],
      ['checking', '正在检查'],
      ['downloading', '下发中'],
    ]) {
      await advance(stage, false, 130)
      await expect(page.getByText(label, { exact: true })).toBeVisible()
      assert.equal(lookups.length, 1, '刷新期间不能重发同一节点查询')
      assert.deepEqual(failedRequests, [], '刷新期间不能取消在途查询')
    }
    // 先返回旧的在线结果，再让补查失败，验证旧缓存确实曾生效，随后被失效。
    lookups[0]({ json: { id: 'node-1', online: true } })
    await expect(page.getByText('正在下载 frp', { exact: true })).toBeVisible()
    await expect.poll(() => lookups.length).toBe(2)
    lookups[1]({ status: 503, json: { error: { code: 'unavailable', message: 'test lookup failure' } } })
    await expect(page.getByText('下发中', { exact: true })).toBeVisible()
    await expect(page.getByText('正在下载 frp', { exact: true })).toHaveCount(0)
    assert.equal(lookups.length, 2, '在途多次刷新只补查一次')
    assert.deepEqual(failedRequests, [])
    console.log('✓ missing node refresh coalesces in-flight requests and drops stale cache on HTTP failure')
  } finally {
    // 即使断言失败，也释放仍被测试故意挂起的请求。
    for (const resolve of lookups) resolve({ status: 503, json: {} })
    await context.close()
  }
}

try {
  if (screenshots) await fs.mkdir(screenshots, { recursive: true })
  await checkMissingNodeRefresh()
  for (const theme of ['light', 'dark']) {
    for (const [width, height] of [[1440, 900], [768, 1024], [360, 780]]) {
      const context = await browser.newContext({ viewport: { width, height }, colorScheme: theme })
      await context.addInitScript((value) => localStorage.setItem('zfrp:theme', value), theme)
      const advance = await fixture(context, width !== 360)
      const page = await context.newPage()
      const errors = []
      page.on('pageerror', (error) => errors.push(error.message))
      const screenshot = (name) => screenshots && page.screenshot({
        path: path.join(screenshots, `sync-${width}-${theme}-${name}.png`), animations: 'disabled',
      })
      try {
        await page.goto(`${baseUrl}/devices?tab=frpc`)
        const badge = (scope, label) => scope.getByText(label, { exact: true }).first()
        await expect(badge(page, '正在下载 frp')).toBeVisible()
        await page.getByRole('button', { name: '详情', exact: true }).click()
        const drawer = page.locator('.n-drawer:visible')
        const note = drawer.locator('.sync-note')
        await expect(note).toContainText(/已用 \d+ 秒.*GitHub 下载约 15 MB.*最长等 15 分钟/)
        const firstNote = await note.innerText()
        await expect(note).not.toHaveText(firstNote)
        for (const [stage, label, expected] of [
          ['verifying', '正在校验', '检查新配置'],
          ['switching', '正在切换', '切换 frp 进程'],
          ['checking', '正在检查', '确认 frp 已启动'],
        ]) {
          await advance(stage)
          await expect(badge(drawer, label)).toBeVisible()
          await expect(note).toContainText(expected)
          await screenshot(stage)
        }
        await advance('downloading', true, 125)
        await expect(note).toContainText('已用 2 分')
        const settings = drawer.getByRole('link', { name: '设置', exact: true })
        await expect(settings).toHaveAttribute('href', '/settings')
        await expect(drawer.getByText(/填写「frp 下载镜像前缀」/)).toBeVisible()
        await expect(drawer.getByText(/否则要等旧下载超时/)).toBeVisible()
        assert.deepEqual(await page.evaluate(() => {
          const drawerContent = document.querySelector('.n-drawer-content')
          const overflows = (el) => el.scrollWidth > el.clientWidth + 1
          return [overflows(document.documentElement), overflows(drawerContent), overflows(drawerContent.querySelector('.sync-apply-alert'))]
        }), [false, false, false])
        const axe = await new AxeBuilder({ page }).include('.status-grid').include('.sync-apply-alert').include('.sync-note').withRules(['color-contrast']).analyze()
        assert.deepEqual(axe.violations.map(({ nodes }) => nodes.map((node) => node.failureSummary)), [])
        await screenshot('slow')
        await advance('downloading', false, 130)
        await expect(badge(drawer, '设备离线')).toBeVisible()
        await expect(note).toContainText('重新连接后会继续')
        await expect(settings).toHaveCount(0)
        await expect(badge(drawer, '正在下载 frp')).toHaveCount(0)
        await screenshot('offline')
        await advance(undefined)
        await expect(badge(drawer, '下发中')).toBeVisible()
        await expect(note).toContainText('正在下发并应用修订 #3')
        await screenshot('legacy')

        for (const route of ['/frps', '/tunnels']) {
          await page.goto(`${baseUrl}${route}`)
          await expect(badge(page, '下发中')).toBeVisible()
          await advance('checking')
          await expect(badge(page, '正在检查')).toBeVisible()
          await page.getByRole('button', { name: '详情', exact: true }).click()
          await expect(badge(drawer, '正在检查')).toBeVisible()
          await expect(drawer.locator('.sync-note')).toContainText('确认 frp 已启动')
          await advance('downloading', false, 130)
          await expect(badge(drawer, '设备离线')).toBeVisible()
          await advance(undefined)
          await expect(badge(drawer, '下发中')).toBeVisible()
        }
        await page.goto(`${baseUrl}/tunnels?tab=visitors`)
        await expect(badge(page, '下发中')).toBeVisible()
        await advance('switching')
        await expect(badge(page, '正在切换')).toBeVisible()
        assert.deepEqual(errors, [])
        console.log(`✓ sync stages, WebSocket updates, layouts and contrast: ${width}px ${theme}`)
      } catch (error) {
        await screenshot('failure')
        throw error
      } finally {
        await context.close()
      }
    }
  }
} finally {
  await browser.close()
  server.close()
}
