import { expect } from '@playwright/test'
import AxeBuilder from '@axe-core/playwright'
import { createHmac } from 'node:crypto'
import { appendFile, readFile } from 'node:fs/promises'

function otp(secret) {
  let bits = ''
  for (const c of secret.replace(/=+$/, '').toUpperCase()) bits += 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'.indexOf(c).toString(2).padStart(5, '0')
  const key = Buffer.from(bits.match(/.{8}/g).map(b => parseInt(b, 2)))
  const counter = Buffer.alloc(8)
  counter.writeBigUInt64BE(BigInt(Math.floor(Date.now() / 30000)))
  const hash = createHmac('sha1', key).update(counter).digest()
  return String((hash.readUInt32BE(hash[19] & 15) & 0x7fffffff) % 1000000).padStart(6, '0')
}

export async function finalMonitor(page, context, secrets, get) {
  const base = process.env.E2E_BASE_URL
  const width = Number(process.env.E2E_WIDTH)
  const suites = [
    ['/logs', '日志分类', ['实例日志', '节点事件', '审计日志']],
    ['/alerts', '告警分类', ['告警记录', '告警规则', '通知渠道']],
    ['/releases', 'frp 版本分类', ['可用版本', '切换任务与进度']],
  ]
  const failures = []
  for (const [path, name, labels] of suites) {
   try {
    await page.goto(new URL(path, base).href)
    const list = page.getByRole('tablist', { name })
    await expect(list).toBeVisible()
    for (const label of labels) await expect(list.getByRole('tab', { name: label })).toBeVisible()
    const first = list.getByRole('tab', { name: labels[0] })
    await first.focus()
    await page.keyboard.press('End')
    const last = list.getByRole('tab', { name: labels.at(-1) })
    await expect(last).toBeFocused()
    await expect(last).toHaveAttribute('aria-selected', 'true')
    const panelId = await last.getAttribute('aria-controls')
    const panel = page.locator(`[id="${panelId}"]`)
    await expect(panel).toHaveAttribute('role', 'tabpanel')
    await expect(panel).toHaveAttribute('aria-labelledby', await last.getAttribute('id'))
    await page.keyboard.press('Home')
    await expect(first).toBeFocused()
    await page.keyboard.press('ArrowRight')
    const second = list.getByRole('tab', { name: labels[1] })
    await expect(second).toBeFocused()
    await expect(second).toHaveAttribute('aria-selected', 'true')
    await page.keyboard.press('ArrowLeft')
    await expect(first).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
    const results = await new AxeBuilder({ page }).analyze()
    const serious = results.violations.filter(v => ['serious', 'critical'].includes(v.impact))
    console.log(`a11y width=${width} page=${path} violations=${JSON.stringify(results.violations.map(v => ({ id: v.id, impact: v.impact, count: v.nodes.length, targets: v.nodes.map(n => n.target) })))}`)
    for (const violation of serious) {
      for (const node of violation.nodes) {
        const metrics = await page.locator(node.target[0]).first().evaluate(el => ({
          clientWidth: el.clientWidth, scrollWidth: el.scrollWidth,
          clientHeight: el.clientHeight, scrollHeight: el.scrollHeight,
          tabIndex: el.tabIndex, focusableChildren: el.querySelectorAll('a[href],button,input,select,textarea,[tabindex]:not([tabindex="-1"])').length,
        }))
        console.log(`a11y element ${violation.id} metrics=${JSON.stringify(metrics)}`)
      }
    }
    expect(serious, `serious/critical axe violations on ${path}`).toEqual([])
   } catch (e) { failures.push(`tabs/a11y ${path}: ${e.message}`); console.log(`FAIL tabs/a11y ${path}`) }
  }

  try {
  await page.goto(new URL('/logs', base).href)
  await page.locator('.filter-instance').click()
  await page.locator('.n-base-select-option').filter({ hasText: 'ui-frpc-connection' }).first().click()
  await expect(page.getByRole('button', { name: '暂停实时' })).toBeEnabled({ timeout: 30000 })
  const client = (await get('/frpc'))?.items?.find(x => x.name === 'ui-frpc-connection')
  expect(client?.id).toBeTruthy()
  const logPath = `/agent-data/instances/${client.id}/logs/frp.log`
  await page.evaluate(() => { window.__t2Frames = []; const start = performance.now(); function tick(t) { window.__t2Frames.push(t); if (t - start < 10000) requestAnimationFrame(tick) }; requestAnimationFrame(tick) })
  for (let batch = 0; batch < 30; batch++) {
    const text = Array.from({ length: 500 }, (_, i) => `2026-12-26 10:00:00.000 [I] t2-burst-${batch}-${i} load record\n`).join('')
    await appendFile(logPath, text)
    await new Promise(resolve => setTimeout(resolve, 200))
  }
  const disk = await readFile(logPath, 'utf8')
  const persisted = (disk.match(/t2-burst-/g) || []).length
  console.log(`high-frequency source persisted=${persisted}/15000`)
  expect(persisted).toBeGreaterThan(10000)
  await expect(page.getByText(/已达到保留行数上限|因限速丢弃|部分较早日志已与当前窗口无重合/).first()).toBeVisible({ timeout: 30000 })
  await expect(page.getByRole('button', { name: '暂停实时' })).toBeEnabled()
  await page.getByRole('button', { name: '暂停实时' }).click()
  await expect(page.getByRole('button', { name: /继续（\+/ })).toBeVisible()
  await page.getByRole('button', { name: /继续（\+/ }).click()
  await page.waitForTimeout(4000)
  const fps = await page.evaluate(() => {
    const a = window.__t2Frames || []
    return { count: a.length, maxGapMs: Math.max(0, ...a.slice(1).map((t, i) => t - a[i])) }
  })
  console.log(`high-frequency real-agent file injection width=${width} lines=15000 frames=${fps.count} max_gap_ms=${fps.maxGapMs}`)
  expect(fps.count).toBeGreaterThan(50)
  expect(fps.maxGapMs).toBeLessThan(2000)

  } catch (e) { failures.push(`high-frequency: ${e.message}`); console.log("FAIL high-frequency") }

  const other = await context.browser().newContext()
  const otherPage = await other.newPage()
  try {
    await otherPage.goto(new URL('/login', base).href)
    if (Date.now() % 30000 > 24000) await new Promise(resolve => setTimeout(resolve, 6500))
    const login = await otherPage.evaluate(async body => (await fetch('/api/v1/auth/login', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })).status, { username: 'admin', password: secrets[1], totp_code: otp(secrets[2]) })
    expect(login).toBe(200)
    await page.goto(new URL('/frps', base).href)
    await page.getByRole('button', { name: '导入现有配置' }).click()
    await page.locator('#import-raw-textarea').fill('bindPort = 17001\n# temporary unsaved draft\n')
    const changedPassword = `T2-next-${Date.now()}-password!`
    secrets.push(changedPassword)
    const invalidationStarted = Date.now()
    const changed = await otherPage.evaluate(async body => (await fetch('/api/v1/auth/password', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })).status, { current_password: secrets[1], new_password: changedPassword })
    expect(changed).toBe(204)
    await expect(page).toHaveURL(/\/login/, { timeout: 5000 })
    console.log(`session invalidation redirect elapsed_ms=${Date.now() - invalidationStarted}`)
    await expect(page.getByText('登录已失效，未提交的导入内容需要重新填写')).toBeVisible()
    await expect(page.locator('#import-raw-textarea')).toHaveCount(0)
    console.log(`PASS: remote session invalidation with import draft at ${width}px`)
  } catch (e) { failures.push(`session/draft: ${e.message}`); console.log("FAIL session/draft") } finally { await other.close() }
  if (failures.length) throw new Error(failures.join("\n"))
  console.log(`PASS: complete browser checks at ${width}px`)
}
