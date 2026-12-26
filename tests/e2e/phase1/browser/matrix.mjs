import { expect } from '@playwright/test'
import { lookup } from 'node:dns/promises'

export async function matrix(page, context, get, width) {
  const url = path => new URL(path, process.env.E2E_BASE_URL).href
  const row = () => page.locator('tr, .mobile-card').filter({ hasText: 'ui-http' }).first()
  const fits = async () => expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
  console.log('matrix: navigation, theme and layout')
  await page.goto(url('/tunnels'))
  if (width === 1440) {
    const sider = page.locator('.app-sider')
    const full = await sider.boundingBox()
    console.log('matrix: sider toggle candidates', await sider.locator('[class*=trigger], [class*=toggle]').evaluateAll(els => els.map(e => ({tag:e.tagName, classes:e.className, role:e.getAttribute('role'), label:e.getAttribute('aria-label')}))))
    await page.locator('.n-layout-toggle-bar').click()
    await expect.poll(async () => (await sider.boundingBox()).width).toBeLessThan(full.width)
    await page.locator('.n-layout-toggle-bar').click()
    await expect.poll(async () => (await sider.boundingBox()).width).toBeGreaterThan(200)
  } else {
    await page.getByRole('button', { name: '打开导航菜单' }).click()
    await expect(page.getByRole('navigation', { name: '移动端主导航' })).toBeVisible()
    await page.keyboard.press('Escape')
    await expect(page.getByRole('navigation', { name: '移动端主导航' })).not.toBeVisible()
  }
  for (const [path, text] of [['/', '总览'], ['/frps', '服务端'], ['/devices', '设备'], ['/tunnels', '隧道'], ['/stats', '流量'], ['/logs', '日志'], ['/alerts', '告警'], ['/releases', 'frp 版本'], ['/backups', '备份'], ['/settings', '设置']]) {
    if (width === 360) await page.getByRole('button', { name: '打开导航菜单' }).click()
    const nav = page.getByRole('navigation', { name: width === 360 ? '移动端主导航' : '主导航' })
    const link = nav.getByRole('link', { name: text, exact: true })
    let focused = false
    for (let i = 0; i < 120; i++) {
      if (await link.evaluate(el => document.activeElement === el)) { focused = true; break }
      await page.keyboard.press('Tab')
    }
    expect(focused, `keyboard could not focus navigation link ${text}`).toBe(true)
    await page.keyboard.press('Enter')
    await expect.poll(() => new URL(page.url()).pathname).toBe(path)
    if (width === 360) await expect(nav).not.toBeVisible()
    await fits()
  }
  for (const target of ['dark', 'light']) {
    const button = page.getByRole('button', { name: target === 'dark' ? '切换到深色模式' : '切换到浅色模式' })
    if (await button.count()) await button.click()
    await expect.poll(() => page.evaluate(() => localStorage.getItem('zfrp:theme'))).toBe(target)
    await expect.poll(() => page.evaluate(() => document.documentElement.dataset.theme)).toBe(target)
    await page.reload()
    await expect.poll(() => page.evaluate(() => localStorage.getItem('zfrp:theme'))).toBe(target)
    await expect.poll(() => page.evaluate(() => document.documentElement.dataset.theme)).toBe(target)
    await fits()
  }
  if (width === 360) {
    for (const path of ['/frps', '/devices', '/tunnels']) {
      await page.goto(url(path)); await expect(page.locator('.mobile-card').first()).toBeVisible(); await fits()
    }
  }
  console.log('matrix: eight tunnel forms')
  await page.goto(url('/tunnels'))
  await page.getByRole('button', { name: '新建隧道', exact: true }).first().click()
  const typeItem = page.locator('.n-form-item').filter({ hasText: '隧道类型（type）' })
  const types = [
    ['TCP', true, false, false, true, true, false, false, false], ['UDP', true, false, false, false, false, false, false, false], ['HTTP', false, true, false, true, true, true, true, true],
    ['HTTPS', false, true, false, true, true, false, false, false], ['TCPMux', false, true, false, true, true, false, true, false], ['STCP', false, false, true, true, false, false, false, false],
    ['SUDP', false, false, true, false, false, false, false, false], ['XTCP', false, false, true, true, false, false, false, false],
  ]
  for (const [type, port, domain, secret, plugin, group, locations, auth, rewrite] of types) {
    await typeItem.locator('.n-base-selection').click()
    await page.locator('.n-base-select-option').filter({ hasText: new RegExp(`^${type} —`) }).first().click()
    for (const [label, present] of [['远程端口（remote_port）', port], ['自定义域名（custom_domains）', domain], ['子域名（subdomain）', domain], ['访问密钥（secrets.secret_key）', secret], ['本地服务映射方式', plugin], ['负载均衡组（lb_group）', group], ['URL 路径前缀（locations）', locations], ['HTTP 基本认证用户', auth], ['HTTP 基本认证密码', auth], ['按 HTTP 用户路由（route_by_http_user）', auth], ['Host 重写（host_header_rewrite）', rewrite]]) {
      const item = page.locator('.n-form-item').filter({ hasText: label })
      if (present) await expect(item).toBeVisible(); else await expect(item).toHaveCount(0)
    }
    const groupKey = page.locator('.n-form-item').filter({ hasText: '负载均衡组密钥（secrets.lb_group_key）' })
    await expect(groupKey).toHaveCount(0)
    if (group) {
      const groupInput = page.getByPlaceholder('可选，如 web-cluster')
      await groupInput.fill('matrix-group')
      await expect(groupKey).toBeVisible()
      await groupInput.clear()
    }
    await expect(page.getByPlaceholder('127.0.0.1')).toBeVisible()
    await expect(page.getByPlaceholder('例如 22 / 8080')).toBeVisible()
  }
  await page.getByRole('button', { name: '取消', exact: true }).last().click()
  // Real conflict against an existing TCP port, before attempting save.
  await page.getByRole('button', { name: '新建隧道', exact: true }).first().click()
  await page.getByPlaceholder('例如：办公室 SSH / NAS Web').fill('matrix-tcp')
  await page.getByPlaceholder('127.0.0.1').fill((await lookup('target')).address)
  await page.getByPlaceholder('例如 22 / 8080').fill('9001')
  await page.getByPlaceholder('留空自动分配').fill('12007')
  await page.getByRole('button', { name: '创建隧道', exact: true }).click()
  await expect.poll(async () => (await get('/tunnels'))?.items?.some(x => x.name === 'matrix-tcp')).toBe(true)
  await page.getByRole('button', { name: '新建隧道', exact: true }).first().click()
  await page.getByPlaceholder('例如：办公室 SSH / NAS Web').fill('matrix-conflict')
  await page.getByPlaceholder('127.0.0.1').fill((await lookup('target')).address)
  await page.getByPlaceholder('例如 22 / 8080').fill('9001')
  await page.getByPlaceholder('留空自动分配').fill('12007')
  await page.getByRole('button', { name: '检查冲突', exact: true }).click()
  await expect(page.getByText('检测到配置冲突')).toBeVisible()
  await page.getByRole('button', { name: '取消', exact: true }).last().click()
  console.log('matrix: TCP conflict checked')
  await page.getByRole('button', { name: '新建隧道', exact: true }).first().click()
  await page.locator('.n-form-item').filter({ hasText: '隧道类型（type）' }).locator('.n-base-selection').click()
  await page.locator('.n-base-select-option').filter({ hasText: /^HTTP —/ }).first().click()
  await page.getByPlaceholder('例如：办公室 SSH / NAS Web').fill('matrix-domain-conflict')
  await page.getByPlaceholder('127.0.0.1').fill((await lookup('target')).address)
  await page.getByPlaceholder('例如 22 / 8080').fill('9003')
  const domains = page.locator('.n-form-item').filter({ hasText: '自定义域名（custom_domains）' })
  await domains.getByRole('button').click()
  await domains.locator('input').fill('ui.t1.invalid')
  await domains.locator('input').press('Enter')
  await page.getByRole('button', { name: '检查冲突', exact: true }).click()
  await expect(page.getByText('检测到配置冲突')).toBeVisible()
  await page.getByRole('button', { name: '取消', exact: true }).last().click()
  console.log('matrix: domain conflict checked')
  // Explicit UI-only response injection; the live server and agent state are
  // unchanged, so this tests rendering rather than deployment semantics.
  let injected
  await page.route('**/api/v1/tunnels?*', async route => {
    const response = await route.fetch()
    const body = await response.json()
    body.items = body.items.map(t => t.name === 'ui-http' ? { ...t, status: injected.status, status_error: injected.status === 'error' ? 'matrix-tunnel-error' : '', sync: { ...t.sync, status: injected.sync, error: injected.sync === 'failed' ? 'matrix-deploy-error' : '' } } : t)
    await route.fulfill({ response, json: body })
  })
  for (const [sync, status, label] of [['pending', 'waiting', '已保存'], ['applying', 'waiting', '下发中'], ['synced', 'running', '已生效'], ['failed', 'waiting', '下发失败'], ['synced', 'error', '隧道错误']]) {
    injected = { sync, status }
    await page.goto(url('/tunnels'))
    await expect(row().getByText(label, { exact: true }).first()).toBeVisible()
  }
  await page.unroute('**/api/v1/tunnels?*')
  console.log('matrix: five statuses rendered with intercepted responses')
}
