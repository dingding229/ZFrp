import { scanAll39, scanPublic39 } from './scan-all39.mjs'
// Fresh isolated panel for each viewport. No credentials are printed.
import { test, expect } from '@playwright/test'
import { createHmac } from 'node:crypto'
import { createServer } from 'node:http'
import { fullFlow } from './full-flow.mjs'

test.setTimeout(900000)

const base = process.env.E2E_BASE_URL
const setup = process.env.E2E_SETUP_TOKEN
const password = process.env.E2E_PASSWORD
const width = Number(process.env.E2E_WIDTH)
if (!base || !setup || !password || ![360, 768, 1440].includes(width)) throw Error('missing browser fixture')

function totp(secret) {
  const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'
  let bits = ''
  for (const c of secret.replace(/=+$/, '').toUpperCase()) {
    const n = alphabet.indexOf(c)
    if (n < 0) throw Error('invalid TOTP secret')
    bits += n.toString(2).padStart(5, '0')
  }
  const key = Buffer.from(bits.match(/.{8}/g).map(b => parseInt(b, 2)))
  const counter = Buffer.alloc(8)
  counter.writeBigUInt64BE(BigInt(Math.floor(Date.now() / 30000)))
  const hash = createHmac('sha1', key).update(counter).digest()
  const offset = hash[19] & 15
  return String((hash.readUInt32BE(offset) & 0x7fffffff) % 1000000).padStart(6, '0')
}

async function fits(page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
  expect(overflow).toBeLessThanOrEqual(1)
}

test('fresh setup, two-factor login and session return without secret leakage', async ({ browser }) => {
  const context = await browser.newContext({ viewport: { width, height: 900 } })
  await context.addInitScript(() => {
    const Native = window.ResizeObserver
    window.__resizeCallbacks = 0
    window.__resizeStats = []
    if (Native) window.ResizeObserver = class extends Native {
      constructor(cb) {
        const record = { callbacks: 0, observes: 0, disconnects: 0 }
        window.__resizeStats.push(record)
        super(function(...args) { window.__resizeCallbacks++; record.callbacks++; return cb.apply(this, args) })
        this.__t2Record = record
      }
      observe(...args) { this.__t2Record.observes++; return super.observe(...args) }
      disconnect() { this.__t2Record.disconnects++; return super.disconnect() }
    }
  })
  const page = await context.newPage()
  let clipboardServer, clipboardPage
  if (process.env.E2E_MATRIX === '1') {
    clipboardServer = createServer((req, res) => { res.end('clipboard reader') })
    await new Promise(resolve => clipboardServer.listen(0, '127.0.0.1', resolve))
    const origin = `http://127.0.0.1:${clipboardServer.address().port}`
    await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin })
    clipboardPage = await context.newPage()
    await clipboardPage.goto(origin)
  }
  page.setDefaultTimeout(15000)
  const visible = []
  const secrets = [setup, password]
  page.on('console', message => visible.push(message.text()))
  page.on('pageerror', error => visible.push(error.message))
  page.on('framenavigated', frame => { if (frame === page.mainFrame()) visible.push(frame.url()) })
  try {
    await page.goto(new URL('/settings', base).href)
    await expect(page).toHaveURL(/\/setup/)
    await scanPublic39(page, 'setup')
    await page.locator('#setup-token').fill(setup)
    await page.locator('#setup-username').fill('admin')
    await page.locator('#setup-password').fill(password)
    await page.locator('#setup-confirm-password').fill(password)
    await fits(page)
    await page.getByRole('button', { name: '创建管理员并进入面板' }).click()
    await expect(page.getByRole('button', { name: '管理员菜单' })).toBeVisible({ timeout: 30000 })
    await page.goto(new URL('/settings', base).href)
    await page.getByRole('tab', { name: '安全验证' }).click()
    await page.getByRole('button', { name: '开启两步验证' }).click()
    await page.locator('#totp-setup-password').fill(password)
    await page.getByRole('button', { name: '下一步' }).click()
    const secret = (await page.locator('.secret-code').innerText()).trim()
    secrets.push(secret)
    // Avoid creating a code near the end of its time window.
    if (Date.now() % 30000 > 25000) await page.waitForTimeout(6000)
    await page.locator('#totp-verify-code').fill(totp(secret))
    await page.getByRole('button', { name: '确认开启' }).click()
    const recovery = (await page.locator('.recovery-item').first().innerText()).trim()
    secrets.push(recovery)
    await page.getByRole('button', { name: '我已妥善保存' }).click()
    await fits(page)
    const theme = page.getByRole('button', { name: /切换到(深色|浅色)模式/ })
    const before = await theme.getAttribute('aria-label')
    await theme.focus()
    await page.keyboard.press('Enter')
    await expect(theme).not.toHaveAttribute('aria-label', before)
    await page.keyboard.press('Tab')
    expect(await page.evaluate(() => document.activeElement !== document.body)).toBeTruthy()
    // Invalidate the actual cookie session, then verify the protected route is restored.
    expect(await page.evaluate(async () => (await fetch('/api/v1/auth/logout', { method: 'POST' })).status)).toBe(204)
    await page.goto(new URL('/tunnels', base).href)
    await expect(page).toHaveURL(/\/login/)
    await scanPublic39(page, 'login')
    await page.locator('#login-username').fill('admin')
    await page.locator('#login-password').fill(password)
    await page.getByRole('button', { name: '登录', exact: true }).click()
    await page.locator('#login-totp').fill(recovery)
    await page.getByRole('button', { name: '验证并登录' }).click()
    await expect.poll(() => new URL(page.url()).pathname).toBe('/tunnels')
    expect(await page.evaluate(async () => (await fetch('/api/v1/auth/me')).status)).toBe(200)
    await fits(page)
    if (process.env.E2E_FULL === '1') { await scanAll39(page, 'fresh'); console.log('browser: starting device flow'); await fullFlow(page, context, secrets, clipboardPage) }
    const storage = await page.evaluate(() => JSON.stringify({ local: { ...localStorage }, session: { ...sessionStorage }, url: location.href }))
    for (const secretValue of secrets) {
      expect(storage.includes(secretValue), 'secret in URL or browser storage').toBe(false)
      expect(visible.some(v => v.includes(secretValue)), 'secret in console or navigation URL').toBe(false)
    }
  } catch (error) {
    const sanitize = value => secrets.reduce((text, secret) => text.split(secret).join('[redacted]'), value)
    console.log('browser diagnostic URL:', sanitize(page.url()))
    console.log('browser diagnostic headings:', sanitize((await page.locator('h1, h2, h3').allInnerTexts()).join(' | ')))
    console.log('browser diagnostic errors:', sanitize(visible.slice(-10).join(' | ')))
    throw error
  } finally {
    if (clipboardServer) await new Promise(resolve => clipboardServer.close(resolve))
    await context.close()
  }
})
