import { expect } from '@playwright/test'

// All edits and confirmations are performed through the UI. Reads and real
// traffic are used only to verify that the described effects occurred.
export async function operations(page, context, get) {
  const url = path => new URL(path, process.env.E2E_BASE_URL).href
  const row = (p, name) => p.locator('tr, .mobile-card').filter({ hasText: name }).first()
  const tunnel = async () => (await get('/tunnels'))?.items?.find(x => x.name.startsWith('ui-http'))
  await page.goto(url('/tunnels'))
  await row(page, 'ui-http').getByRole('button', { name: '编辑', exact: true }).click()
  await page.getByPlaceholder('例如：办公室 SSH / NAS Web').fill('ui-http-edited')
  await page.getByRole('button', { name: '保存修改', exact: true }).click()
  await expect.poll(async () => (await tunnel())?.name).toBe('ui-http-edited')
  console.log('browser: edit succeeded')

  // An independently stale editor must merge non-overlapping changes rather
  // than silently discard either operator's edits.
  await row(page, 'ui-http-edited').getByRole('button', { name: '编辑', exact: true }).click()
  await page.getByPlaceholder('可选备注说明').fill('from-first-editor')
  const other = await context.newPage()
  other.setDefaultTimeout(15000)
  try {
    await other.goto(url('/tunnels'))
    await row(other, 'ui-http-edited').getByRole('button', { name: '编辑', exact: true }).click()
    await other.getByPlaceholder('例如：办公室 SSH / NAS Web').fill('ui-http-merged')
    await other.getByRole('button', { name: '保存修改', exact: true }).click()
    await expect.poll(async () => (await tunnel())?.name).toBe('ui-http-merged')
    await page.getByRole('button', { name: '保存修改', exact: true }).click()
    await expect(page.getByText('隧道在打开编辑后已被其他操作修改（stale_object）')).toBeVisible()
    await page.getByRole('button', { name: '确认以上合并结果' }).click()
    await page.getByRole('button', { name: '保存修改', exact: true }).click()
    await expect.poll(async () => {
      const t = await tunnel()
      return t?.name === 'ui-http-merged' && t?.remark === 'from-first-editor'
    }).toBe(true)
  } finally { await other.close() }
  console.log('browser: concurrent edits merged')

  await page.goto(url('/tunnels'))
  await page.getByRole('button', { name: '新建隧道', exact: true }).first().click()
  await page.locator('.n-form-item').filter({ hasText: '隧道类型（type）' }).locator('.n-base-selection').click()
  await page.locator('.n-base-select-option').filter({ hasText: 'HTTP' }).first().click()
  await page.getByPlaceholder('例如：办公室 SSH / NAS Web').fill('ui-conflict')
  await page.getByPlaceholder('例如 22 / 8080').fill('9003')
  const domain = page.locator('.n-form-item').filter({ hasText: '自定义域名（custom_domains）' })
  await domain.getByRole('button').click()
  await domain.locator('input').fill('ui.t1.invalid')
  await domain.locator('input').press('Enter')
  await page.getByRole('button', { name: '检查冲突', exact: true }).click()
  await expect(page.getByText('检测到配置冲突')).toBeVisible()
  await page.getByRole('button', { name: '取消', exact: true }).last().click()
  console.log('browser: duplicate domain warning shown')

  const item = () => row(page, 'ui-http-merged')
  await item().getByRole('checkbox').check()
  await page.getByRole('button', { name: '批量停用' }).click()
  await expect(page.getByText(/停用后这些隧道会立即停止转发服务/)).toBeVisible()
  await page.getByRole('button', { name: '确认停用', exact: true }).click()
  await expect.poll(async () => (await tunnel())?.enabled).toBe(false)
  await expect.poll(async () => {
    try { return (await context.request.get('http://ui.t1.invalid:18080/', { timeout: 3000 })).status() === 200 }
    catch { return false }
  }, { timeout: 120000, intervals: [2000] }).toBe(false)
  await item().getByRole('checkbox').check()
  await page.getByRole('button', { name: '批量启用' }).click()
  await expect.poll(async () => (await tunnel())?.enabled).toBe(true)
  await expect.poll(async () => {
    try { return (await context.request.get('http://ui.t1.invalid:18080/', { timeout: 3000 })).status() === 200 }
    catch { return false }
  }, { timeout: 120000, intervals: [2000] }).toBe(true)
  console.log('browser: batch stop/start matches traffic')
  await item().getByRole('button', { name: '删除', exact: true }).click()
  await expect(page.getByText('删除隧道会同时删除指向它的所有访问端，并下发更新后的配置到设备。')).toBeVisible()
  await page.getByRole('button', { name: '确认删除', exact: true }).click()
  await expect.poll(async () => await tunnel()).toBeUndefined()
  console.log('browser: deletion confirmed')
}
