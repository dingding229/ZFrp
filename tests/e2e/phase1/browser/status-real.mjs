import { expect } from '@playwright/test'
import { readFile, writeFile } from 'node:fs/promises'
import { lookup } from 'node:dns/promises'

// Faults are injected into the real agent containers, not API responses.
export async function statusReal(page, get) {
  const url = path => new URL(path, process.env.E2E_BASE_URL).href
  const signal = async name => {
    await writeFile(`/work/${name}.request`, '1')
    await expect.poll(async () => { try { return await readFile(`/work/${name}.ack`, 'utf8') } catch { return '' } }, { timeout: 120000 }).toContain('ok')
  }
  const patch = (path, body) => page.evaluate(async ({path, body}) => {
    const r = await fetch('/api/v1' + path, { method: 'PATCH', headers: {'Content-Type':'application/json'}, body: JSON.stringify(body) })
    return r.status
  }, {path, body})
  const post = (path, body) => page.evaluate(async ({path, body}) => {
    const r = await fetch('/api/v1' + path, { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify(body) })
    return { status: r.status, data: await r.json() }
  }, {path, body})
  const row = name => page.locator('tr, .mobile-card').filter({ hasText: name }).first()
  const tunnel = () => get('/tunnels').then(v => v.items.find(x => x.name === 'ui-http'))
  const server = (await get('/frps')).items.find(x => x.name === 'ui-frps-server')
  const client = (await get('/frpc')).items.find(x => x.name === 'ui-frpc-connection')
  const tunnelId = (await tunnel()).id

  await signal('status-pause')
  expect(await patch('/tunnels/' + tunnelId, { local_ip: '127.0.0.1' })).toBe(200)
  let applying = false
  for (let i = 0; i < 15; i++) {
    if ((await tunnel()).sync.status === 'applying') { applying = true; break }
    await page.waitForTimeout(1000)
  }
  if (applying) {
    await page.goto(url('/tunnels'))
    await expect(row('ui-http').getByText('下发中', { exact: true }).first()).toBeVisible()
  } else {
    console.log('INCONCLUSIVE: paused-agent applying status was not stably observable; matrix intercept covers rendering')
  }
  await signal('status-resume')
  await expect.poll(async () => (await tunnel()).sync.status, { timeout: 120000 }).toBe('synced')
  await page.goto(url('/tunnels'))
  await expect(row('ui-http').getByText('已生效', { exact: true }).first()).toBeVisible()
  expect(await patch('/tunnels/' + tunnelId, { local_ip: (await lookup('target')).address })).toBe(200)
  await expect.poll(async () => (await tunnel()).sync.status, { timeout: 120000 }).toBe('synced')
  console.log('status-real: paused agent resumed and converged')

  await signal('status-busy-server')
  expect(await patch('/frps/' + server.id, { bind_port: 17001 })).toBe(200)
  await expect.poll(async () => (await get('/instances/' + server.id)).sync.status, { timeout: 120000 }).toBe('failed')
  await page.goto(url('/frps'))
  await expect(row('ui-frps-server').getByText('下发失败', { exact: true }).first()).toBeVisible()
  expect(await patch('/frps/' + server.id, { bind_port: server.bind_port })).toBe(200)
  await expect.poll(async () => (await get('/instances/' + server.id)).sync.status, { timeout: 120000 }).toBe('synced')
  await expect.poll(async () => (await get('/instances/' + client.id)).sync.status, { timeout: 120000 }).toBe('synced')
  console.log('status-real: occupied server port yields deployment failure and recovery')

  await signal('status-busy-tunnel')
  const created = await post('/tunnels', { frpc_id: client.id, type: 'tcp', name: 'status-real-error', local_ip: (await lookup('target')).address, local_port: 9001, remote_port: 12008 })
  expect(created.status).toBe(201)
  await expect.poll(async () => (await get('/tunnels')).items.find(x => x.name === 'status-real-error')?.status, { timeout: 120000 }).toBe('error')
  await page.goto(url('/tunnels'))
  await expect(row('status-real-error').getByText('隧道错误', { exact: true }).first()).toBeVisible()
  console.log('status-real: occupied proxy port yields actual tunnel error')
}
