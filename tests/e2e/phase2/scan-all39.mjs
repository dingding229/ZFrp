import { expect } from '@playwright/test'
import AxeBuilder from '@axe-core/playwright'

const base = process.env.E2E_BASE_URL
const width = Number(process.env.E2E_WIDTH)
const tabNames = {'/devices?tab=frpc': /frpc 连接/, '/logs?tab=events': '节点事件', '/logs?tab=audit': '审计日志', '/alerts?tab=rules': '告警规则', '/alerts?tab=channels': '通知渠道', '/releases?tab=jobs': '切换任务与进度'}
const paths = ['/', '/frps', '/devices', '/devices?tab=frpc', '/tunnels', '/stats', '/logs', '/logs?tab=events', '/logs?tab=audit', '/alerts', '/alerts?tab=rules', '/alerts?tab=channels', '/releases', '/releases?tab=jobs', '/backups', '/settings']

export async function scanAll39(page, phase) {
  const failures = []
  for (const path of paths) {
    try {
      await page.goto(new URL(path, base).href)
      await expect(page.locator('.app-header')).toBeVisible({ timeout: 45000 })
      await page.waitForTimeout(1000)
      if (tabNames[path]) await expect(page.getByRole('tab', {name:tabNames[path]})).toHaveAttribute('aria-selected','true', {timeout:15000})
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
      if (overflow > 1) failures.push(`${path}: document overflow=${overflow}`)
      const result = await new AxeBuilder({ page }).analyze()
      const summary = result.violations.map(v => ({id: v.id, impact: v.impact, targets: v.nodes.map(n => n.target)}))
      console.log(`SCAN39 phase=${phase} width=${width} page=${path} overflow=${overflow} violations=${JSON.stringify(summary)}`)
      const unexpected = result.violations.filter(v => ['serious','critical'].includes(v.impact) && !(
        v.id === 'aria-required-attr' && v.nodes.every(n => n.target.some(t => String(t).includes('n-card-header')))
      ))
      if (unexpected.length) failures.push(`${path}: ${unexpected.map(v => v.id).join(',')}`)
      if (path === '/tunnels' && width !== 360) {
        const start = await page.evaluate(() => ({ total:window.__resizeCallbacks, stats:window.__resizeStats.map(x => ({...x})) }))
        await page.waitForTimeout(3000)
        const end = await page.evaluate(() => ({ total:window.__resizeCallbacks, stats:window.__resizeStats.map(x => ({...x})) }))
        const delta = end.total-start.total
        const stats = end.stats.map((x,i) => ({ callbacks:x.callbacks-(start.stats[i]?.callbacks || 0), observes:x.observes-(start.stats[i]?.observes || 0), disconnects:x.disconnects-(start.stats[i]?.disconnects || 0) })).filter(x => x.callbacks > 3)
        console.log(`RESIZE39 phase=${phase} width=${width} idle_callbacks_3s=${delta} observers=${JSON.stringify(stats)}`)
        if (stats.some(x => x.callbacks > 5 && x.disconnects > 5 && x.observes > 5)) failures.push(`${path}: repeated disconnect/reobserve callbacks=${delta}/3s`)
      }
    } catch (e) {
      failures.push(`${path}: ${e.message}`)
      console.log(`SCAN39_ERROR phase=${phase} width=${width} page=${path}: ${e.message}`)
    }
  }
  if (failures.length) {
    console.log(`SCAN39_FAILURES phase=${phase} width=${width}: ${JSON.stringify(failures)}`)
    // Continue into the real-data flow and all widths; final outcome is nonzero.
    await page.evaluate(f => { window.__scan39Failures = (window.__scan39Failures || []).concat(f) }, failures)
    await page.context().addCookies([{ name: 't2_scan39_failed', value: '1', domain: 'panel', path: '/' }])
  }
}

export async function keyboard39(page) {
  await page.goto(new URL('/tunnels',base).href)
  await expect(page.getByText('ui-http').first()).toBeVisible({ timeout: 45000 })
  if (width === 360) {
    console.log('KEYBOARD39 width=360 mobile cards, horizontal table not applicable')
    if ((await page.context().cookies()).some(c => c.name === 't2_scan39_failed')) throw new Error('one or more scans failed')
    return
  }
  const regions=page.locator('[role="region"][aria-label*="可横向滚动"]:visible')
  if (await regions.count() === 0 && width === 1440) {
    const anyOverflow=await page.locator('.desktop-table-wrap').evaluateAll(els => els.some(el => el.scrollWidth > el.clientWidth+1 || [...el.querySelectorAll('.n-scrollbar-container')].some(n => n.scrollWidth > n.clientWidth+1)))
    if (anyOverflow) throw new Error('overflowing table has no keyboard region')
    console.log('KEYBOARD39 width=1440 no horizontal overflow on populated tunnel table')
    if ((await page.context().cookies()).some(c => c.name === 't2_scan39_failed')) throw new Error('one or more scans failed')
    return
  }
  const region=regions.first()
  await expect(region).toBeVisible({ timeout: 15000 })
  const initial=await region.evaluate(el => { el.scrollLeft=0; return el.scrollLeft })
  await region.focus()
  await expect(region).toBeFocused()
  await page.waitForTimeout(2000)
  await expect(region).toBeFocused()
  for (let i=0;i<5;i++) await page.keyboard.press('ArrowRight')
  await page.waitForTimeout(500)
  const after=await region.evaluate(el => el.scrollLeft)
  console.log(`KEYBOARD39 width=${width} before=${initial} after=${after}`)
  expect(after).toBeGreaterThan(initial)
  if ((await page.context().cookies()).some(c => c.name === 't2_scan39_failed')) throw new Error('one or more scans failed')
}

export async function scanPublic39(page, label) {
  const result = await new AxeBuilder({ page }).analyze()
  const summary = result.violations.map(v => ({id:v.id, impact:v.impact, targets:v.nodes.map(n => n.target)}))
  console.log(`SCAN39 phase=public width=${width} page=${label} violations=${JSON.stringify(summary)}`)
  const serious = result.violations.filter(v => ['serious','critical'].includes(v.impact) && !(v.id === 'aria-required-attr' && v.nodes.every(n => n.target.some(t => String(t).includes('n-card-header')))))
  if (serious.length) await page.context().addCookies([{name:'t2_scan39_failed',value:'1',domain:'panel',path:'/'}])
}
