import { test, expect } from '@playwright/test'

test.setTimeout(180000)
test('new pages and their primary tabs are usable without horizontal overflow', async ({ browser }) => {
  const width = Number(process.env.E2E_WIDTH)
  const context = await browser.newContext({ viewport: { width, height: 900 } })
  await context.addInitScript(() => {
    const Native = window.WebSocket
    window.__testSockets = []
    window.WebSocket = class extends Native {
      constructor(...args) { super(...args); window.__testSockets.push(this) }
    }
  })
  const page = await context.newPage()
  page.setDefaultTimeout(15000)
  try {
    await page.goto(new URL('/setup', process.env.E2E_BASE_URL).href)
    await page.locator('#setup-token').fill(process.env.E2E_SETUP_TOKEN)
    await page.locator('#setup-username').fill('admin')
    await page.locator('#setup-password').fill(process.env.E2E_PASSWORD)
    await page.locator('#setup-confirm-password').fill(process.env.E2E_PASSWORD)
    await page.getByRole('button', { name: '创建管理员并进入面板' }).click()
    await expect(page.getByRole('button', { name: '管理员菜单' })).toBeVisible({ timeout: 30000 })
    const pages = [
      ['/', '总览', []],
      ['/frps', '服务端（frps）', []],
      ['/devices', '设备与连接', []],
      ['/tunnels', '隧道与访问端', []],
      ['/settings', '系统与安全设置', []],
      ['/logs', '日志与审计', ['实例日志', '节点事件', '审计日志']],
      ['/stats', '流量统计', []],
      ['/alerts', '告警中心', ['告警记录', '告警规则', '通知渠道']],
      ['/releases', 'frp 版本管理', ['可用版本', '切换任务与进度']],
      ['/backups', '备份与恢复', ['备份列表', '定时备份', '从备份恢复']],
    ]
    for (const [path, title, tabs] of pages) {
      await page.goto(new URL(path, process.env.E2E_BASE_URL).href)
      await expect(page.getByRole('heading', { name: title, exact: true })).toBeVisible()
      for (const tab of tabs) {
        const item = page.locator('.n-tabs-tab').filter({ hasText: tab }).first()
        await expect(item).toBeVisible()
        console.log(`tab semantic attributes ${path} ${tab}: ${JSON.stringify(await item.evaluate(e => ({ role: e.getAttribute('role'), tabindex: e.getAttribute('tabindex'), html: e.outerHTML.slice(0, 900) })))}`)
        await item.click()
        expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth), `${path} ${tab}`).toBeLessThanOrEqual(1)
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth), path).toBeLessThanOrEqual(1)
      console.log(`PASS: ${path} primary navigation and tabs at ${width}px`)
    }
    if (width === 1440) {
      await page.goto(new URL('/backups', process.env.E2E_BASE_URL).href)
      await expect.poll(() => page.evaluate(() => window.__testSockets.filter(s => s.readyState === WebSocket.OPEN).length), { timeout: 30000 }).toBeGreaterThan(0)
      const firstCount = await page.evaluate(() => window.__testSockets.length)
      await page.evaluate(() => window.__testSockets.findLast(s => s.readyState === WebSocket.OPEN).close())
      await expect.poll(() => page.evaluate(() => window.__testSockets.length), { timeout: 30000 }).toBeGreaterThan(firstCount)
      await expect.poll(() => page.evaluate(() => window.__testSockets.filter(s => s.readyState === WebSocket.OPEN).length), { timeout: 30000 }).toBeGreaterThan(0)
      // Wait for the page's subscription to settle, then create through its real API.
      await page.waitForTimeout(1500)
      const response = await page.evaluate(async () => {
        const r = await fetch('/api/v1/backups', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ passphrase: 'T2-live-backup-test-passphrase' }) })
        return { status: r.status, data: await r.json() }
      })
      expect(response.status).toBe(202)
      let filename
      await expect.poll(async () => {
        const backups = await page.evaluate(async () => (await fetch('/api/v1/backups?page=1&page_size=100')).json())
        const found = backups.items.find(x => x.id === response.data.id && x.status === 'succeeded')
        filename = found?.file_name
        return filename || ''
      }, { timeout: 60000, intervals: [1000] }).not.toBe('')
      await expect(page.getByText(filename, { exact: true }).first()).toBeVisible({ timeout: 30000 })
      const sockets = await page.evaluate(() => window.__testSockets.length)
      expect(await page.evaluate(async () => (await fetch('/api/v1/auth/logout', { method: 'POST' })).status)).toBe(204)
      await expect.poll(() => page.evaluate(n => window.__testSockets.slice(0, n).every(s => s.readyState === WebSocket.CLOSED), sockets), { timeout: 30000 }).toBe(true)
      console.log('PASS: WebSocket reconnect, live backup update and session invalidation')
    }
  } finally { await context.close() }
})
