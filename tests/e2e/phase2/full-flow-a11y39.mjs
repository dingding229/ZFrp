import { scanAll39, keyboard39 } from './scan-all39.mjs'
import { expect } from '@playwright/test'
import { writeFile, readFile } from 'node:fs/promises'
import { lookup } from 'node:dns/promises'
import { operations } from './operations.mjs'
import { offlineFlow } from './offline.mjs'
import { controls } from './controls.mjs'
import { deletes } from './deletes.mjs'
import { matrix } from './matrix.mjs'
import { statusReal } from './status-real.mjs'

// The host-side fixture waits for these UI-created one-time codes and only
// then starts the real agents; it never creates or substitutes enrollments.
export async function fullFlow(page, context, secrets, clipboardPage) {
  const readClipboard = async () => { await clipboardPage.bringToFront(); const value = await clipboardPage.evaluate(() => navigator.clipboard.readText()); await page.bringToFront(); return value }
  const base = process.env.E2E_BASE_URL
  const url = path => new URL(path, base).href
  const choice = async (label, text) => {
    await page.locator('.n-form-item').filter({ hasText: label }).locator('.n-base-selection').click()
    await page.locator('.n-base-select-option').filter({ hasText: text }).first().click()
  }
  const enroll = async (name, role) => {
    await page.goto(url('/devices'))
    await page.getByRole('button', { name: '创建注册码', exact: true }).first().click()
    await page.getByPlaceholder('例如：香港公网机 / 公司 NAS').fill(name)
    await page.getByText(role === 'frps' ? 'frps（公网服务端）' : 'frpc（内网设备）', { exact: true }).click()
    const allow = page.getByRole('checkbox', { name: /我已了解明文传输风险/ })
    if (await allow.isVisible()) await allow.check()
    await page.getByRole('button', { name: '生成注册码与安装命令' }).click()
    const code = (await page.locator('.enroll-result .cmd-pre').first().innerText()).trim()
    expect(code).toMatch(/^[A-Za-z0-9]+$/)
    secrets.push(code)
    if (clipboardPage && role === 'frps') {
      expect(await page.evaluate(() => isSecureContext)).toBe(false)
      const block = page.locator('.cmd-block').filter({ has: page.getByRole('button', { name: '复制安装命令' }) })
      const expected = (await block.locator('pre').innerText()).trim()
      await block.getByRole('button', { name: '复制安装命令' }).click()
      expect((await readClipboard()).trim()).toBe(expected)
      console.log('matrix: install command copied through HTTP fallback')
    }
    await page.getByRole('button', { name: '我已复制，关闭' }).click()
    return code
  }
  console.log('browser: creating frps enrollment')
  const serverCode = await enroll('ui-frps', 'frps')
  console.log('browser: creating frpc enrollment')
  const clientCode = await enroll('ui-frpc', 'frpc')
  console.log('browser: starting real agents')
  await writeFile('/work/ui-codes.env', `E2E_CODE_FRPS1=${serverCode}\nE2E_CODE_FRPC1=${clientCode}\n`, { mode: 0o600 })
  const get = path => page.evaluate(async p => {
    const r = await fetch(`/api/v1${p}`)
    if (!r.ok) return null
    return r.json()
  }, path)
  await expect.poll(async () => {
    const result = await get('/nodes?page=1&page_size=100')
    return result?.items?.filter(x => ['ui-frps', 'ui-frpc'].includes(x.name) && x.online).length || 0
  }, { timeout: 180000, intervals: [2000] }).toBe(2)
  console.log('browser: creating frps')
  await page.goto(url('/frps'))
  await page.getByRole('button', { name: '新建 frps', exact: true }).first().click()
  await choice('部署节点', 'ui-frps')
  await page.getByPlaceholder('例如：香港公网节点').fill('ui-frps-server')
  await page.getByPlaceholder('例如：frp.example.com 或 1.2.3.4').fill('frps1')
  await page.getByPlaceholder('如 80').fill('18080')
  const frpsToken = `UiToken-${Date.now()}-abcdefghijklmnop`
  secrets.push(frpsToken)
  await page.getByPlaceholder('留空自动生成').first().fill(frpsToken)
  await page.getByRole('button', { name: '创建 frps', exact: true }).click()
  await expect.poll(async () => (await get('/frps'))?.items?.find(x => x.name === 'ui-frps-server')?.id, { timeout: 30000 }).toBeTruthy()
  console.log('browser: creating frpc')
  await page.goto(url('/devices'))
  await page.getByRole('button', { name: '连接 frps', exact: true }).first().click()
  await choice('目标设备（frpc / hybrid）', 'ui-frpc')
  await choice('连接的服务端（frps）', 'ui-frps-server')
  await page.getByPlaceholder('例如：公司内网 → 香港 frps').fill('ui-frpc-connection')
  await page.getByRole('button', { name: '建立连接', exact: true }).click()
  await expect.poll(async () => (await get('/frpc'))?.items?.find(x => x.name === 'ui-frpc-connection')?.id, { timeout: 30000 }).toBeTruthy()
  console.log('browser: creating HTTP tunnel')
  await page.goto(url('/tunnels'))
  await page.getByRole('button', { name: '新建隧道', exact: true }).first().click()
  await choice('所属设备连接（frpc）', 'ui-frpc-connection')
  const typeItem = page.locator('.n-form-item').filter({ hasText: '隧道类型（type）' })
  await typeItem.locator('.n-base-selection').click()
  await page.locator('.n-base-select-option').filter({ hasText: 'HTTP' }).first().click()
  await page.getByPlaceholder('例如：办公室 SSH / NAS Web').fill('ui-http')
  await page.getByPlaceholder('127.0.0.1').fill((await lookup('target')).address)
  await page.getByPlaceholder('例如 22 / 8080').fill('9003')
  const domain = page.locator('.n-form-item').filter({ hasText: '自定义域名（custom_domains）' })
  await domain.getByRole('button').click()
  await domain.locator('input').fill('ui.t1.invalid')
  await domain.locator('input').press('Enter')
  await page.getByRole('button', { name: '创建隧道', exact: true }).click()
  await expect.poll(async () => (await get('/tunnels'))?.items?.find(x => x.name === 'ui-http'), { timeout: 30000 }).toBeTruthy()
  await expect(page.getByText(/ui\.t1\.invalid:18080/).first()).toBeVisible()
  if (clipboardPage) {
    const button = page.getByRole('button', { name: '复制访问地址' }).first()
    const expectedAddress = (await button.locator('..').locator('span.mono').innerText()).trim()
    await button.click()
    expect((await readClipboard()).trim()).toBe(expectedAddress)
    console.log('matrix: access address copied through HTTP fallback')
  }
  const remote = await context.newPage()
  try {
    await expect.poll(async () => {
      try {
        const response = await remote.goto('http://ui.t1.invalid:18080/', { timeout: 4000 })
        return response?.status() === 200 && (await remote.textContent('body')) === 'http:e2e-payload'
      } catch { return false }
    }, { timeout: 180000, intervals: [2000] }).toBe(true)
  } finally { await remote.close() }
  await expect.poll(async () => (await get('/tunnels'))?.items?.find(x => x.name === 'ui-http')?.sync?.status, { timeout: 120000 }).toBe('synced')
  if (process.env.E2E_STATUS_REAL === '1') await statusReal(page, get)
  if (process.env.E2E_MATRIX === '1') await matrix(page, context, get, Number(process.env.E2E_WIDTH))
  if (process.env.E2E_CONTROLS === '1') await controls(page, context, get)
  if (process.env.E2E_DELETES === '1') await deletes(page, context, get)
  if (process.env.E2E_OPERATIONS === '1') await operations(page, context, get)
  if (process.env.E2E_OFFLINE === '1') await offlineFlow(page, get)
  const seeded = await page.evaluate(async () => {
    const send = (path, payload) => fetch('/api/v1'+path, {method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)}).then(r=>r.status)
    return {
      channel: await send('/alert-channels', {name:'a11y-fixture-channel',type:'webhook',enabled:false,webhook:{url:'https://example.com/'}}),
      rule: await send('/alert-rules', {name:'a11y-fixture-rule',type:'node_offline',channel_ids:[],params:{}}),
      backup: await send('/backups', {passphrase:'a11y-fixture-backup-passphrase'}),
    }
  })
  expect(seeded.channel).toBe(201)
  expect(seeded.rule).toBe(201)
  expect(seeded.backup).toBe(202)
  await expect.poll(async () => (await get('/backups?page=1&page_size=100'))?.items?.some(b => b.status === 'succeeded'), {timeout:120000,intervals:[1000]}).toBe(true)
  const ack = name => expect.poll(async () => { try { return await readFile(`/work/${name}.ack`, 'utf8') } catch { return '' } }, {timeout:120000,intervals:[1000]}).toContain('ok')
  await writeFile('/work/offline1.request', '1'); await ack('offline1')
  try {
    await expect.poll(async () => (await get('/nodes?page=1&page_size=100'))?.items?.find(x => x.name === 'ui-frpc')?.online, {timeout:120000,intervals:[1000]}).toBe(false)
    await expect.poll(async () => (await get('/alert-events?page=1&page_size=100'))?.items?.length || 0, {timeout:120000,intervals:[1000]}).toBeGreaterThan(0)
  } finally {
    await writeFile('/work/online1.request', '1'); await ack('online1')
  }
  await expect.poll(async () => (await get('/nodes?page=1&page_size=100'))?.items?.find(x => x.name === 'ui-frpc')?.online, {timeout:120000,intervals:[1000]}).toBe(true)
  const sourceInstance=(await get('/frpc?page=1&page_size=100'))?.items?.find(x => x.name === 'ui-frpc-connection')
  const upgrade=await page.evaluate(async id => (await fetch('/api/v1/upgrades',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({version:'0.72.1',instance_ids:[id]})})).status,sourceInstance?.id)
  console.log(`SCAN39 upgrade-job seed status=${upgrade}`)
  if (upgrade === 202) await expect.poll(async () => (await get('/upgrades?page=1&page_size=100'))?.items?.length || 0, {timeout:120000,intervals:[1000]}).toBeGreaterThan(0)
  await scanAll39(page, 'populated')
  await keyboard39(page)
}
