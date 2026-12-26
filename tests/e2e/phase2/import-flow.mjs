import { expect } from '@playwright/test'
import { lookup } from 'node:dns/promises'

// Run after fullFlow: two enrolled agents, a real frps/frpc and target exist.
export async function importFlow(page, context, get) {
  const url = path => new URL(path, process.env.E2E_BASE_URL).href
  const select = async (id, name) => {
    await page.locator(id).click()
    await page.locator('.n-base-select-option').filter({ hasText: name }).first().click()
  }
  const preview = async () => {
    const next = page.getByRole('button', { name: /下一步：查看预览明细/ })
    await expect(next).toBeEnabled({ timeout: 30000 })
    await next.click()
  }
  const finish = async () => {
    await page.getByRole('button', { name: /下一步：确认导入/ }).click()
    await page.getByText('我已确认：导入后实例为停止状态', { exact: false }).click()
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await expect(page.getByText('配置导入完成')).toBeVisible({ timeout: 30000 })
    await expect(page.getByText(/当前状态为.*已停止/)).toBeVisible()
    await page.getByRole('button', { name: '关闭抽屉' }).click()
  }
  await page.goto(url('/frps'))
  await page.getByRole('button', { name: '导入现有配置' }).click()
  await page.locator('#import-raw-textarea').fill('bindPort = 17001\nauth.method = "token"\nauth.token = "temporary-import-token"\n')
  await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
  await select('#import-node-select', 'ui-frps')
  await page.locator('#import-public-host').fill('frps1')
  await page.locator('#import-instance-name').fill('imported-server')
  await preview()
  await expect(page.locator('.n-drawer').getByText(/17001/).first()).toBeVisible()
  await finish()
  let server
  await expect.poll(async () => { server = (await get('/frps'))?.items?.find(x => x.name === 'imported-server'); return server?.id }, { timeout: 30000 }).toBeTruthy()
  await expect.poll(async () => (await get('/instances/' + server.id))?.desired_state).toBe('stopped')
  await page.goto(url('/frps'))
  await page.locator('tr, .mobile-card').filter({ hasText: 'imported-server' }).first().getByRole('button', { name: '详情', exact: true }).click()
  await page.getByRole('button', { name: '启动', exact: true }).click()
  await expect.poll(async () => (await get('/instances/' + server.id))?.state, { timeout: 120000 }).toBe('running')
  await page.goto(url('/devices'))
  await page.getByRole('button', { name: '导入现有配置' }).click()
  const address = (await lookup('target')).address
  await page.locator('#import-raw-textarea').fill(`serverAddr = "frps1"\nserverPort = 17001\nauth.method = "token"\nauth.token = "temporary-import-token"\n[[proxies]]\nname = "imported-tcp"\ntype = "tcp"\nlocalIP = "${address}"\nlocalPort = 9001\nremotePort = 12009\n`)
  await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
  await select('#import-node-select', 'ui-frpc')
  await select('#import-frps-select', 'imported-server')
  await page.locator('#import-instance-name').fill('imported-client')
  await preview()
  await expect(page.locator('#tunnel-name-0')).toHaveValue('imported-tcp')
  await finish()
  let client
  await expect.poll(async () => { client = (await get('/frpc'))?.items?.find(x => x.name === 'imported-client'); return client?.id }, { timeout: 30000 }).toBeTruthy()
  await expect.poll(async () => (await get('/instances/' + client.id))?.desired_state).toBe('stopped')
  await page.goto(url('/devices'))
  await page.getByRole('tab', { name: /frpc 连接/ }).click()
  await page.locator('tr, .mobile-card').filter({ hasText: 'imported-client' }).first().getByRole('button', { name: '详情', exact: true }).click()
  await page.getByRole('button', { name: '启动', exact: true }).click()
  await expect.poll(async () => (await get('/instances/' + client.id))?.state, { timeout: 120000 }).toBe('running')
  const net = await import('node:net')
  await expect.poll(async () => await new Promise(resolve => {
    const c = net.createConnection({ host: 'frps1', port: 12009 }, () => c.write('e2e-payload'))
    c.setTimeout(3000); c.on('data', b => { c.destroy(); resolve(b.toString().includes('e2e-payload')) }); c.on('error', () => resolve(false)); c.on('timeout', () => { c.destroy(); resolve(false) })
  }), { timeout: 120000, intervals: [2000] }).toBe(true)
  console.log('PASS: official-style imports previewed, initially stopped, manually started, TCP traffic passed')
  await page.goto(url('/frps'))
  await page.getByRole('button', { name: '导入现有配置' }).click()
  await page.locator('#import-raw-textarea').fill('bindPort = 17001\n')
  await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
  await select('#import-node-select', 'ui-frps')
  await page.locator('#import-public-host').fill('frps1')
  await preview()
  await expect(page.locator('.n-drawer').getByText(/冲突|占用/).first()).toBeVisible({ timeout: 30000 })
  console.log('PASS: import reports conflicting listening port')
}
