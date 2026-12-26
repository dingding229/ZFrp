// Requires a fresh, fully integrated test panel and a provisioned administrator.
// Deliberately not executed before the phase-one branches have merged.
import { test, expect } from '@playwright/test'

const baseURL = process.env.E2E_BASE_URL
const username = process.env.E2E_USERNAME
const password = process.env.E2E_PASSWORD
if (!baseURL || !username || !password) {
  throw new Error('E2E_BASE_URL, E2E_USERNAME and E2E_PASSWORD are required')
}

async function fits(page) {
  const overflow = await page.evaluate(() => ({
    viewport: document.documentElement.clientWidth,
    width: document.documentElement.scrollWidth,
  }))
  expect(overflow.width, 'document must not overflow horizontally').toBeLessThanOrEqual(overflow.viewport + 1)
}

for (const width of [1440, 360]) {
  test(`login, navigation and create dialogs at ${width}px`, async ({ browser }) => {
    const context = await browser.newContext({ viewport: { width, height: 900 } })
    const page = await context.newPage()
    try {
      await page.goto(new URL('/login', baseURL).href)
      await page.getByPlaceholder('输入管理员用户名').fill(username)
      await page.getByPlaceholder('输入管理员密码').fill(password)
      await fits(page)
      await page.getByRole('button', { name: '登录', exact: true }).click()
      await expect(page.getByRole('button', { name: '管理员菜单' })).toBeVisible({ timeout: 30000 })
      for (const [route, heading, action, dialog] of [
        ['/frps', '服务端（frps）', '新建 frps', '新建 frps'],
        ['/devices', '设备与连接', '创建注册码', '创建注册码'],
        ['/tunnels', '隧道与访问端', '新建隧道', '新建隧道'],
      ]) {
        await page.goto(new URL(route, baseURL).href)
        await expect(page.getByText(heading, { exact: true }).first()).toBeVisible()
        await fits(page)
        const button = page.getByRole('button', { name: action, exact: true }).first()
        await expect(button).toBeVisible()
        await button.click()
        await expect(page.getByText(dialog, { exact: true }).last()).toBeVisible()
        await fits(page)
        await page.keyboard.press('Escape')
      }
    } finally {
      await context.close()
    }
  })
}
