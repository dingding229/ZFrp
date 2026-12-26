import { test, expect } from '@playwright/test'

test.setTimeout(180000)
test('new pages and their primary tabs are usable without horizontal overflow', async ({ browser }) => {
  const width = Number(process.env.E2E_WIDTH)
  const context = await browser.newContext({ viewport: { width, height: 900 } })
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
        await page.getByRole('tab', { name: tab, exact: true }).click()
        await expect(page.getByRole('tab', { name: tab, exact: true })).toHaveAttribute('aria-selected', 'true')
        expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth), `${path} ${tab}`).toBeLessThanOrEqual(1)
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth), path).toBeLessThanOrEqual(1)
      console.log(`PASS: ${path} primary navigation and tabs at ${width}px`)
    }
  } finally { await context.close() }
})
