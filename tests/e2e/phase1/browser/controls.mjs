import { expect } from '@playwright/test'

export async function controls(page, context, get) {
  const url = path => new URL(path, process.env.E2E_BASE_URL).href
  const row = name => page.locator('tr, .mobile-card').filter({ hasText: name }).first()
  const reachable = async () => {
    try { return (await context.request.get('http://ui.t1.invalid:18080/', { timeout: 3000 })).status() === 200 }
    catch { return false }
  }
  for (const [kind, name] of [['frps', 'ui-frps-server'], ['frpc', 'ui-frpc-connection']]) {
    const item = (await get('/' + kind)).items.find(x => x.name === name)
    const view = () => get('/instances/' + item.id)
    const open = async () => {
      await page.goto(url(kind === 'frps' ? '/frps' : '/devices'))
      if (kind === 'frpc') await page.getByRole('tab', { name: /frpc 连接/ }).click()
      await row(name).getByRole('button', { name: '详情', exact: true }).click()
    }
    await open()
    await page.getByRole('button', { name: '停止', exact: true }).click()
    await expect(page.getByText(kind === 'frps' ? /所有经由它的隧道将无法访问/ : /该连接上的.*条隧道都将离线/)).toBeVisible()
    await page.getByRole('button', { name: '确认停止', exact: true }).click()
    await expect.poll(async () => (await view())?.state, { timeout: 120000 }).toBe('stopped')
    await expect.poll(reachable, { timeout: 120000, intervals: [2000] }).toBe(false)
    await open()
    await page.getByRole('button', { name: '启动', exact: true }).click()
    await expect.poll(async () => (await view())?.state, { timeout: 120000 }).toBe('running')
    await expect.poll(reachable, { timeout: 120000, intervals: [2000] }).toBe(true)
    await open()
    await page.getByRole('button', { name: '重启', exact: true }).click()
    await expect(page.getByText(/隧道.*短暂中断/)).toBeVisible()
    const restartReply = page.waitForResponse(r => r.url().includes(`/instances/${item.id}/control`) && r.request().method() === 'POST')
    await page.getByRole('button', { name: '确认重启', exact: true }).click()
    expect((await restartReply).status()).toBe(202)
    await expect.poll(async () => (await view())?.state, { timeout: 120000 }).toBe('running')
    await expect.poll(reachable, { timeout: 120000, intervals: [2000] }).toBe(true)
    console.log(`browser: ${kind} stop/start and restart confirmed`)
  }
}
