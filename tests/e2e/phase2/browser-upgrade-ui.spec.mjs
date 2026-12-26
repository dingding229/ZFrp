// Browser rendering test: all services are real except GET /upgrades, whose
// response is deliberately injected to exercise transient and rollback states.
import { test, expect } from '@playwright/test'
test.setTimeout(120000)
test('upgrade progress and rollback reason are distinguishable', async ({ browser }) => {
  const width = Number(process.env.E2E_WIDTH)
  const context = await browser.newContext({ viewport: { width, height: 900 } })
  const page = await context.newPage()
  try {
    await page.goto(new URL('/setup', process.env.E2E_BASE_URL).href)
    await page.locator('#setup-token').fill(process.env.E2E_SETUP_TOKEN)
    await page.locator('#setup-username').fill('admin')
    await page.locator('#setup-password').fill(process.env.E2E_PASSWORD)
    await page.locator('#setup-confirm-password').fill(process.env.E2E_PASSWORD)
    await page.getByRole('button', { name: '创建管理员并进入面板' }).click()
    await expect(page.getByRole('button', { name: '管理员菜单' })).toBeVisible({ timeout: 30000 })
    const base = { target_version: '0.72.1', created_at: '2026-01-01T00:00:00Z', finished_at: null }
    const item = { instance_name: 'test-instance', node_name: 'test-node', from_version: '0.72.0', error_code: '', error_message: '' }
    const running = { ...base, id: 'ui-test-running', status: 'running', items: [{ ...item, instance_id: 'ui-instance-a', status: 'switching' }] }
    const rollback = { ...base, id: 'ui-test-rollback', status: 'failed', finished_at: '2026-01-01T00:01:00Z', items: [{ ...item, instance_id: 'ui-instance-b', status: 'rolled_back', error_code: 'fixture_failed', error_message: '测试：新进程健康检查失败' }] }
    await page.route('**/api/v1/upgrades?*', route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ items: [running, rollback], page: 1, page_size: 20, total: 2 }) }))
    await page.goto(new URL('/releases?tab=jobs', process.env.E2E_BASE_URL).href)
    await expect(page.getByText('正在切换二进制并重启实例')).toBeVisible()
    await expect(page.getByText('测试：新进程健康检查失败')).toBeVisible()
    await expect(page.getByText(/已自动回退至 0\.72\.0/)).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
    console.log(`PASS: injected upgrade progress and rollback presentation at ${width}px`)
  } finally { await context.close() }
})
