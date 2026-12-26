import { expect } from '@playwright/test'
import { writeFile, readFile } from 'node:fs/promises'
import { lookup } from 'node:dns/promises'

export async function offlineFlow(page, get) {
  const url = path => new URL(path, process.env.E2E_BASE_URL).href
  const row = name => page.locator('tr, .mobile-card').filter({ hasText: name }).first()
  const nodes = () => get('/nodes?page=1&page_size=100')
  const node = () => nodes().then(x => x?.items?.find(n => n.name === 'ui-frpc'))
  const tunnel = () => get('/tunnels').then(x => x?.items?.find(t => t.name === 'ui-http'))
  const signal = async name => { await writeFile(`/work/${name}.request`, '1') }
  const ack = async name => {
    await expect.poll(async () => { try { return await readFile(`/work/${name}.ack`, 'utf8') } catch { return '' } },
      { timeout: 120000, intervals: [1000] }).toContain('ok')
  }
  await signal('offline1'); await ack('offline1')
  await expect.poll(async () => (await node())?.online, { timeout: 120000 }).toBe(false)
  await page.goto(url('/tunnels'))
  await row('ui-http').getByRole('button', { name: '编辑', exact: true }).click()
  await page.getByPlaceholder('127.0.0.1').fill('127.0.0.1')
  await page.getByRole('button', { name: '保存修改', exact: true }).click()
  await expect.poll(async () => (await tunnel())?.local_ip).toBe('127.0.0.1')
  await expect.poll(async () => (await tunnel())?.sync?.status, { timeout: 30000 }).toBe('pending')
  await page.goto(url('/tunnels'))
  await expect(row('ui-http').getByText('已保存', { exact: true })).toBeVisible()
  await expect(row('ui-http').getByText('离线', { exact: true })).toBeVisible()
  await signal('online1'); await ack('online1')
  await expect.poll(async () => (await node())?.online, { timeout: 120000 }).toBe(true)
  await expect.poll(async () => (await tunnel())?.sync?.status, { timeout: 120000 }).toBe('synced')
  await page.goto(url('/tunnels'))
  await row('ui-http').getByRole('button', { name: '编辑', exact: true }).click()
  await page.getByPlaceholder('127.0.0.1').fill((await lookup('target')).address)
  await page.getByRole('button', { name: '保存修改', exact: true }).click()
  await expect.poll(async () => (await tunnel())?.sync?.status, { timeout: 120000 }).toBe('synced')
  await page.goto(url('/tunnels'))
  await row('ui-http').getByRole('button', { name: '删除', exact: true }).click()
  await page.getByRole('button', { name: '确认删除', exact: true }).click()
  await expect.poll(tunnel).toBeUndefined()
  console.log('browser: offline change waited and applied after reconnect')

  await signal('offline2'); await ack('offline2')
  await expect.poll(async () => (await node())?.online, { timeout: 120000 }).toBe(false)
  const nodeId = (await node()).id
  await page.goto(url('/devices'))
  await page.getByRole('tab', { name: /frpc 连接/ }).click()
  const connection = row('ui-frpc-connection')
  await connection.getByRole('button', { name: '删除', exact: true }).click()
  await expect(page.getByText('将通知设备停止并移除该 frpc 实例。若其下仍有隧道或访问端，删除会被拒绝。')).toBeVisible()
  await page.getByRole('button', { name: '确认删除', exact: true }).click()
  await expect.poll(async () => (await get('/frpc'))?.items?.find(x => x.name === 'ui-frpc-connection')?.instance?.deleting).toBe(true)
  await page.getByRole('tab', { name: /设备列表/ }).click()
  await row('ui-frpc').getByRole('button', { name: '详情', exact: true }).click()
  await page.getByRole('button', { name: '解除管理', exact: true }).click()
  const dialog = page.locator('.confirm-dialog')
  await expect(dialog.getByText('不会停止设备上的 frp')).toBeVisible()
  await expect(dialog.getByText('更换相关 frps 的 token')).toBeVisible()
  await dialog.getByPlaceholder('ui-frpc').fill('ui-frpc')
  await dialog.getByRole('button', { name: '确认解除管理', exact: true }).click()
  await expect.poll(async () => (await get('/frpc'))?.items?.some(x => x.name === 'ui-frpc-connection')).toBe(false)
  await expect.poll(async () => (await get(`/nodes/${nodeId}/orphans`))?.items?.length).toBe(1)
  await signal('process-check'); await ack('process-check')
  console.log('browser: detach warning matched retained running frpc and orphan')
}
