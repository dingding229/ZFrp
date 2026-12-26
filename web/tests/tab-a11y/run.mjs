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
    const url = new URL(req.url || '/', 'http://127.0.0.1')
    const p = url.pathname

    if (p === '/api/v1/auth/setup') return json(res, 200, { initialized: true })
    if (p === '/api/v1/auth/me') {
      return json(res, 200, { username: 'admin', totp_enabled: false, session_expires_at: now })
    }
    if (p === '/api/v1/nodes') return json(res, 200, { items: [], page: 1, page_size: 100, total: 0 })
    if (p === '/api/v1/frps') return json(res, 200, { items: [] })
    if (p === '/api/v1/frpc') return json(res, 200, { items: [] })
    if (p === '/api/v1/instances') return json(res, 200, { items: [] })
    if (p === '/api/v1/alert-events' || p === '/api/v1/audit-logs' || p === '/api/v1/node-events') {
      return json(res, 200, { items: [], page: 1, page_size: 20, total: 0 })
    }
    if (p === '/api/v1/frp-releases') {
      return json(res, 200, {
        items: [],
        cache_status: 'ok',
        last_success_at: now,
        error_reason: null,
      })
    }
    if (p === '/api/v1/upgrade-jobs') return json(res, 200, { items: [] })
    if (p === '/api/v1/ws') {
      res.writeHead(400)
      return res.end()
    }
    if (p.startsWith('/api/')) return json(res, 200, { items: [] })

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

async function verifyTabsA11y(page, { pathName, expectedTabs }) {
  await page.goto(`${baseUrl}${pathName}`, { waitUntil: 'networkidle' })
  const tablist = page.locator('[role="tablist"]')
  await tablist.waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(await tablist.getAttribute('aria-orientation'), 'horizontal')

  const tabs = page.locator('[role="tab"]')
  assert.equal(await tabs.count(), expectedTabs.length, `${pathName} should expose ${expectedTabs.length} role=tab elements`)

  for (let i = 0; i < expectedTabs.length; i += 1) {
    const tab = tabs.nth(i)
    assert.equal(await tab.textContent(), expectedTabs[i].label)
    assert.equal(await tab.getAttribute('tabindex'), i === 0 ? '0' : '-1')
    assert.equal(await tab.getAttribute('aria-selected'), i === 0 ? 'true' : 'false')
    const controlsId = await tab.getAttribute('aria-controls')
    assert.ok(controlsId && controlsId.length > 0)
  }

  // 验证激活的 tabpanel 与第一个 tab 关联
  const activePanelId = await tabs.nth(0).getAttribute('aria-controls')
  const activePanel = page.locator(`#${activePanelId}`)
  await activePanel.waitFor({ state: 'visible', timeout: 8000 })
  assert.equal(await activePanel.getAttribute('role'), 'tabpanel')
  assert.equal(await activePanel.getAttribute('aria-labelledby'), await tabs.nth(0).getAttribute('id'))

  // 键盘聚焦首个 tab 并用 ArrowRight / End / Home 切换，核对焦点与 aria-selected / tabindex 同步变化
  await tabs.nth(0).focus()
  await page.keyboard.press('ArrowRight')
  await page.waitForTimeout(100)
  assert.equal(await tabs.nth(1).getAttribute('aria-selected'), 'true')
  assert.equal(await tabs.nth(1).getAttribute('tabindex'), '0')
  assert.equal(await tabs.nth(0).getAttribute('aria-selected'), 'false')
  assert.equal(await tabs.nth(0).getAttribute('tabindex'), '-1')
  const focusedAfterRight = await page.evaluate(() => document.activeElement?.getAttribute('data-tab-name'))
  assert.equal(focusedAfterRight, expectedTabs[1].name, `${pathName} focus should move to second tab on ArrowRight`)

  await page.keyboard.press('End')
  await page.waitForTimeout(100)
  const lastIdx = expectedTabs.length - 1
  assert.equal(await tabs.nth(lastIdx).getAttribute('aria-selected'), 'true')
  assert.equal(await page.evaluate(() => document.activeElement?.getAttribute('data-tab-name')), expectedTabs[lastIdx].name)

  await page.keyboard.press('Home')
  await page.waitForTimeout(100)
  assert.equal(await tabs.nth(0).getAttribute('aria-selected'), 'true')
  assert.equal(await page.evaluate(() => document.activeElement?.getAttribute('data-tab-name')), expectedTabs[0].name)

  console.log(`✓ ${pathName} tabs WAI-ARIA + keyboard navigation passed!`)
}

const { server, baseUrl } = await startMockServer()
const browser = await chromium.launch({ headless: true })

try {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 800 } })
  const page = await ctx.newPage()

  await verifyTabsA11y(page, {
    pathName: '/logs',
    expectedTabs: [
      { name: 'instance', label: '实例日志' },
      { name: 'events', label: '节点事件' },
      { name: 'audit', label: '审计日志' },
    ],
  })

  await verifyTabsA11y(page, {
    pathName: '/alerts',
    expectedTabs: [
      { name: 'events', label: '告警记录' },
      { name: 'rules', label: '告警规则' },
      { name: 'channels', label: '通知渠道' },
    ],
  })

  await verifyTabsA11y(page, {
    pathName: '/releases',
    expectedTabs: [
      { name: 'catalog', label: '可用版本' },
      { name: 'jobs', label: '切换任务与进度' },
    ],
  })

  console.log('ALL_TAB_A11Y_TESTS_PASSED')
} finally {
  await browser.close()
  server.close()
}
