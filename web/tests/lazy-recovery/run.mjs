import assert from 'node:assert/strict'
import fs from 'node:fs'
import http from 'node:http'
import path from 'node:path'
import { createRequire } from 'node:module'

const require = createRequire(import.meta.url)
const pwPath = fs.existsSync('/tmp/pw/node_modules/playwright-core/index.mjs')
  ? '/tmp/pw/node_modules/playwright-core/index.mjs'
  : 'playwright-core'
const { chromium } = await import(pwPath).catch(() => require('playwright-core'))

const distDir = path.resolve(process.env.DIST_DIR || path.resolve(process.cwd(), '../../dist'))

const MIME_TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
}

function json(res, status, data) {
  res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8' })
  res.end(JSON.stringify(data))
}

function startMockServer() {
  const now = new Date().toISOString()
  const server = http.createServer((req, res) => {
    const rawPath = (req.url || '/').split('?')[0]
    const p = rawPath.startsWith('/') ? rawPath : '/'

    if (p === '/api/v1/auth/setup') return json(res, 200, { initialized: true })
    if (p === '/api/v1/auth/me') {
      return json(res, 200, { username: 'admin', totp_enabled: false, session_expires_at: now })
    }
    if (p === '/api/v1/backups') {
      return json(res, 200, { items: [], page: 1, page_size: 20, total: 0 })
    }
    if (p === '/api/v1/frps') return json(res, 200, { items: [] })
    if (p === '/api/v1/frpc') return json(res, 200, { items: [] })
    if (p === '/api/v1/nodes') return json(res, 200, { items: [], page: 1, page_size: 100, total: 0 })
    if (p === '/api/v1/tunnels') return json(res, 200, { items: [], page: 1, page_size: 20, total: 0 })
    if (p === '/api/v1/settings') {
      return json(res, 200, {
        public_url: '',
        timezone: 'UTC',
        frp_download_mirror: '',
        event_retention_days: 30,
        audit_retention_days: 90,
        hourly_stats_days: 30,
        daily_stats_days: 365,
      })
    }
    if (p === '/api/v1/stats/traffic') {
      const hour = new Date(Date.now() - 3600_000)
      hour.setUTCMinutes(0, 0, 0)
      return json(res, 200, {
        granularity: 'hour',
        total: { bytes_in: 1024, bytes_out: 2048 },
        points: [
          {
            at: hour.toISOString(),
            bytes_in: 1024,
            bytes_out: 2048,
            max_conns: 3,
          },
        ],
      })
    }
    if (p === '/api/v1/traffic/top') {
      return json(res, 200, { items: [], dimension: 'tunnel' })
    }
    if (p === '/api/v1/instances') return json(res, 200, { items: [] })
    if (p === '/api/v1/instances/ins_1/logs') {
      return json(res, 200, { items: [], next_cursor: null, has_more: false })
    }
    if (p === '/api/v1/ws') {
      res.writeHead(400)
      return res.end()
    }
    if (p.startsWith('/api/')) {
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

  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address()
      resolve({ server, baseUrl: `http://127.0.0.1:${addr.port}` })
    })
  })
}

const { server, baseUrl } = await startMockServer()
const browser = await chromium.launch({ headless: true })

try {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } })
  const page = await ctx.newPage()

  // 1) 按需弹窗组件 chunk 404 -> 展示错误提示 -> 恢复 200 后点击“重试加载”成功打开
  let failBackupModal = true
  const backupHandler = async (route) => {
    if (failBackupModal) {
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'Not Found' })
    } else {
      await route.continue()
    }
  }
  await page.route('**/assets/CreateBackupModal-*.js*', backupHandler)

  await page.goto(`${baseUrl}/backups`, { waitUntil: 'networkidle' })
  await page.getByRole('button', { name: '立即备份' }).first().click()
  await page.getByText('创建备份弹窗加载失败').waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(await page.getByRole('button', { name: '重试加载' }).isVisible(), true)
  assert.equal(await page.getByRole('button', { name: '刷新页面' }).isVisible(), true)

  failBackupModal = false
  await page.getByRole('button', { name: '重试加载' }).click()
  await page.getByText('立即创建加密备份').waitFor({ state: 'visible', timeout: 8000 })
  await page.keyboard.press('Escape')
  await page.unroute('**/assets/CreateBackupModal-*.js*', backupHandler)
  console.log('✓ Async modal chunk 404 -> retry recovery passed!')

  // 2) 路由 chunk 404 -> 停留在原页、保留导入草稿且不清空 -> 恢复 200 后点击“重试打开”成功
  let failLogsRoute = true
  const logsRouteHandler = async (route) => {
    if (failLogsRoute) {
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'Not Found' })
    } else {
      await route.continue()
    }
  }
  await page.route('**/assets/LogsView-*.js*', logsRouteHandler)

  await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
  await page.getByRole('button', { name: '导入现有配置' }).click()
  const textarea = page.locator('textarea').first()
  await textarea.waitFor({ state: 'visible', timeout: 8000 })
  await textarea.fill('bindPort = 7000\nauth.token = "keep-draft-secret"')

  page.on('dialog', (dialog) => void dialog.accept())
  await page.getByRole('link', { name: '日志' }).dispatchEvent('click')
  await page.getByText('页面打开失败', { exact: true }).waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(new URL(page.url()).pathname, '/frps', 'route chunk 404 must keep user on /frps')
  assert.equal(
    await textarea.inputValue(),
    'bindPort = 7000\nauth.token = "keep-draft-secret"',
    'failed route navigation must not clear import draft',
  )

  failLogsRoute = false
  await page.getByRole('button', { name: '重试打开' }).click()
  await page.waitForURL((u) => u.pathname === '/logs', { timeout: 8000 })
  await page.getByRole('heading', { name: '日志' }).waitFor({ state: 'visible', timeout: 8000 })
  await page.unroute('**/assets/LogsView-*.js*', logsRouteHandler)
  console.log('✓ Route chunk 404 preserves draft -> retry recovery passed!')

  // 3) Chart.js chunk 404 -> 不缓存拒绝的 Promise -> 恢复 200 后“重试加载”成功绘出折线图
  let failChart = true
  const chartHandler = async (route) => {
    if (failChart) {
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'Not Found' })
    } else {
      await route.continue()
    }
  }
  await page.route('**/assets/chart-*.js*', chartHandler)

  await page.goto(`${baseUrl}/stats`, { waitUntil: 'networkidle' })
  await page.getByText('图表库加载失败').waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(await page.getByRole('button', { name: '重试加载' }).isVisible(), true)

  failChart = false
  await page.getByRole('button', { name: '重试加载' }).click()
  await page
    .locator('canvas[aria-label="入站与出站流量趋势折线图，缺失时段已断开"]')
    .waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(await page.getByText('图表库加载失败').count(), 0)
  await page.unroute('**/assets/chart-*.js*', chartHandler)
  console.log('✓ Chart.js chunk 404 -> retry recovery passed!')

  // 4) 共享依赖子 chunk 加载失败（例如 ImportConfigDrawer 静态依赖 Step-*.js 404）：
  // 首次展示重试按钮；点击“重试加载”后若仍失败，移除重试按钮，仅保留手动“刷新页面”提示
  let failSharedDep = true
  const sharedDepHandler = async (route) => {
    if (failSharedDep) {
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'Not Found' })
    } else {
      await route.continue()
    }
  }
  await page.route('**/assets/Step-*.js*', sharedDepHandler)

  await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
  await page.getByRole('button', { name: '导入现有配置' }).click()
  await page.getByText('导入现有配置加载失败').waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(await page.getByRole('button', { name: '重试加载' }).count(), 1)
  assert.equal(await page.getByRole('button', { name: '刷新页面' }).count(), 1)

  failSharedDep = false
  await page.getByRole('button', { name: '重试加载' }).click()
  await page.getByText('请手动刷新页面').waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(
    await page.getByRole('button', { name: '重试加载' }).count(),
    0,
    'after one-shot retry fails on shared dependency chunk, retry button must disappear',
  )
  assert.equal(await page.getByRole('button', { name: '刷新页面' }).isVisible(), true)
  await page.unroute('**/assets/Step-*.js*', sharedDepHandler)
  console.log('✓ Shared dependency chunk exhaustion hides Retry and instructs manual reload!')

  // 5) 非法双斜杠路径（如 //evil.example/missing）路由模块失败 -> 点“刷新页面”必须落回站内安全路径 /
  let failNotFoundChunk = true
  const notFoundHandler = async (route) => {
    if (failNotFoundChunk) {
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'Not Found' })
    } else {
      await route.continue()
    }
  }
  await page.route('**/assets/NotFoundView-*.js*', notFoundHandler)

  await page.goto(`${baseUrl}//evil.example/missing`, { waitUntil: 'domcontentloaded' })
  await page.getByText('页面打开失败', { exact: true }).waitFor({ state: 'visible', timeout: 8000 })
  failNotFoundChunk = false
  await page.getByRole('button', { name: '刷新页面' }).click()
  await page.waitForURL((u) => u.origin === baseUrl && u.pathname === '/', { timeout: 8000 })
  assert.equal(new URL(page.url()).origin, baseUrl)
  assert.equal(new URL(page.url()).pathname, '/')
  await page.unroute('**/assets/NotFoundView-*.js*', notFoundHandler)
  console.log('✓ Unsafe // target path sanitizes reload to /!')

  // 6) 路由 chunk 持续 404 时：首次失败点“重试打开”仍 404 -> 重试按钮消失，仅剩“刷新页面”
  const persistent404Handler = async (route) => {
    await route.fulfill({ status: 404, contentType: 'text/plain', body: 'Not Found' })
  }
  await page.route('**/assets/LogsView-*.js*', persistent404Handler)

  await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
  await page.getByRole('link', { name: '日志' }).click()
  await page.getByText('页面打开失败', { exact: true }).waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(await page.getByRole('button', { name: '重试打开' }).count(), 1)
  assert.equal(await page.getByRole('button', { name: '刷新页面' }).count(), 1)

  await page.getByRole('button', { name: '重试打开' }).click()
  await page.getByText('原地重试仍失败').waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(
    await page.getByRole('button', { name: '重试打开' }).count(),
    0,
    'when persistent route 404 fails after one-shot retry, retry button must disappear',
  )
  assert.equal(await page.getByRole('button', { name: '刷新页面' }).isVisible(), true)
  await page.unroute('**/assets/LogsView-*.js*', persistent404Handler)
  console.log('✓ Persistent route 404 removes Retry after 1 attempt and leaves reload only!')

  console.log('ALL_LAZY_RECOVERY_TESTS_PASSED')
} finally {
  await browser.close()
  server.close()
}
