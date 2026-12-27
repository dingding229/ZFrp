import assert from 'node:assert/strict'
import fs from 'node:fs'
import http from 'node:http'
import path from 'node:path'
import { createRequire } from 'node:module'

const requireFrom = process.env.PW_DIR
  ? path.join(process.env.PW_DIR, 'package.json')
  : import.meta.url
const require = createRequire(requireFrom)
const { chromium } = require('playwright-core')
const AxeBuilder = require('@axe-core/playwright').default

const distDir = path.resolve(process.env.DIST_DIR || path.resolve(process.cwd(), '../../dist'))
const screenshotDir = process.env.SCREENSHOT_DIR ? path.resolve(process.env.SCREENSHOT_DIR) : ''

const MIME_TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
}

const SAMPLE_COMPOSE = [
  '# 保存为 docker-compose.agent.yml，权限设为 600；接入后删除注册码并重建容器。',
  'services:',
  '  agent:',
  '    image: "ghcr.io/example/zfrp:0.1.0"',
  '    container_name: zfrp-agent',
  '    restart: unless-stopped',
  '    network_mode: host',
  '    command: [agent]',
  '    environment:',
  '      ZFRP_PANEL_URL: "https://panel.example.com"',
  '      ZFRP_ENROLL_CODE: "enroll_test_code_0123456789abcdef0123456789abcdef"',
  '      # ZFRP_ALLOW_INSECURE: "true"',
  '    volumes: ["./agent-data:/var/lib/zfrp-agent"]',
  '',
].join('\n')

const SAMPLE_INSTALL_CMD =
  'curl -fsSL https://panel.example.com/install.sh | sh -s -- --panel https://panel.example.com'

const SAMPLE_CODE = 'enroll_test_code_0123456789abcdef0123456789abcdef'
const LONG_CODE = `enroll_very_long_code_${'a1b2c3d4e5f6g7h8'.repeat(12)}`
const LONG_COMPOSE = SAMPLE_COMPOSE.replace(SAMPLE_CODE, LONG_CODE)

function json(res, status, data) {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
  })
  res.end(JSON.stringify(data))
}

function startMockServer() {
  const now = new Date().toISOString()
  let enrollVariant = 'normal'
  const server = http.createServer((req, res) => {
    const rawPath = (req.url || '/').split('?')[0]
    const p = rawPath.startsWith('/') ? rawPath : '/'

    if (p === '/api/v1/auth/setup') return json(res, 200, { initialized: true })
    if (p === '/api/v1/auth/me') {
      return json(res, 200, { username: 'admin', totp_enabled: false, session_expires_at: now })
    }
    if (p === '/api/v1/settings') {
      return json(res, 200, {
        public_url: 'https://panel.example.com',
        timezone: 'Asia/Shanghai',
        frp_download_mirror: '',
        event_retention_days: 30,
        audit_retention_days: 90,
        hourly_stats_days: 30,
        daily_stats_days: 365,
      })
    }
    if (p === '/api/v1/enrollments' && req.method === 'POST') {
      const useLong = enrollVariant === 'long'
      return json(res, 201, {
        id: useLong ? 'enr_test_long' : 'enr_test_1',
        code: useLong ? LONG_CODE : SAMPLE_CODE,
        expires_at: new Date(Date.now() + 30 * 60_000).toISOString(),
        install_command: SAMPLE_INSTALL_CMD,
        compose: useLong ? LONG_COMPOSE : SAMPLE_COMPOSE,
      })
    }
    if (p === '/api/v1/ws') {
      res.writeHead(400)
      return res.end()
    }
    if (p.startsWith('/api/')) {
      return json(res, 200, { items: [], page: 1, page_size: 20, total: 0 })
    }

    let filePath = path.join(distDir, p === '/' ? 'index.html' : p)
    if (!filePath.startsWith(distDir) || !fs.existsSync(filePath) || fs.statSync(filePath).isDirectory()) {
      filePath = path.join(distDir, 'index.html')
    }
    const ext = path.extname(filePath)
    res.writeHead(200, { 'Content-Type': MIME_TYPES[ext] || 'application/octet-stream' })
    fs.createReadStream(filePath).pipe(res)
  })

  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address()
      resolve({
        server,
        setVariant: (v) => {
          enrollVariant = v
        },
        baseUrl: `http://127.0.0.1:${addr.port}`,
      })
    })
  })
}

const { server, setVariant, baseUrl } = await startMockServer()
const browser = await chromium.launch({ headless: true })

if (screenshotDir) {
  fs.mkdirSync(screenshotDir, { recursive: true })
}

const VIEWPORTS = [
  { name: '1440', width: 1440, height: 900 },
  { name: '768', width: 768, height: 1024 },
  { name: '360', width: 360, height: 780 },
]
const THEMES = ['light', 'dark']

try {
  for (const theme of THEMES) {
    for (const vp of VIEWPORTS) {
      const ctx = await browser.newContext({
        viewport: { width: vp.width, height: vp.height },
        permissions: ['clipboard-read', 'clipboard-write'],
      })
      await ctx.addInitScript((t) => {
        try {
          localStorage.setItem('zfrp:theme', t)
        } catch {
          // ignore
        }
      }, theme)

      const page = await ctx.newPage()
      await page.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
      await page.getByRole('button', { name: /创建注册码/ }).first().click()
      await page.getByPlaceholder('例如：香港公网机 / 公司 NAS').fill('edge-node-01')
      await page.getByRole('button', { name: '生成注册码与安装命令' }).click()
      await page.getByText('Docker Compose 示例（已填入面板地址和注册码）').waitFor({
        state: 'visible',
        timeout: 8000,
      })

      // 1) Check copied Compose matches SAMPLE_COMPOSE verbatim
      await page.getByRole('button', { name: '复制 Compose' }).click()
      const copiedCompose = await page.evaluate(() => navigator.clipboard.readText())
      assert.equal(copiedCompose, SAMPLE_COMPOSE, `${theme}@${vp.name}: copied Compose content changed`)

      // 2) Check layout geometry, divider, padding alignment, step structure, no horizontal overflow
      const metrics = await page.evaluate(() => {
        const modal = document.querySelector('.n-modal[role="dialog"]')
        const header = document.querySelectorAll('.cmd-header')[2]
        const composePre = document.querySelector('.cmd-pre--compose')
        const shortPre = document.querySelector('.cmd-pre:not(.cmd-pre--compose)')
        const hint = document.querySelector('.cmd-hint')
        const steps = [...document.querySelectorAll('.cmd-hint .cmd-steps > li')]
        const codes = [...document.querySelectorAll('.cmd-hint .cmd-code')]
        const headerStyle = header ? getComputedStyle(header) : null
        const preStyle = composePre ? getComputedStyle(composePre) : null
        const shortStyle = shortPre ? getComputedStyle(shortPre) : null
        const hintStyle = hint ? getComputedStyle(hint) : null

        return {
          modalOverflow: modal ? modal.scrollWidth - modal.clientWidth : 999,
          docOverflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
          composeVerticalOverflow: composePre ? composePre.scrollHeight - composePre.clientHeight : 999,
          composeHorizontalOverflow: composePre ? composePre.scrollWidth - composePre.clientWidth : 999,
          hintHorizontalOverflow: hint ? hint.scrollWidth - hint.clientWidth : 999,
          shortMaxHeight: shortStyle?.maxHeight,
          composeMaxHeight: preStyle?.maxHeight,
          hintBorderTopWidth: hintStyle?.borderTopWidth,
          hintFontSize: hintStyle?.fontSize,
          hintPaddingLeft: hintStyle?.paddingLeft,
          prePaddingLeft: preStyle?.paddingLeft,
          headerPaddingLeft: headerStyle?.paddingLeft,
          stepCount: steps.length,
          codeCount: codes.length,
          stepTexts: steps.map((li) => li.innerText.replace(/\s+/g, ' ').trim()),
        }
      })

      assert.ok(metrics.modalOverflow <= 1, `${theme}@${vp.name}: modal overflow ${JSON.stringify(metrics)}`)
      assert.ok(metrics.docOverflow <= 1, `${theme}@${vp.name}: document overflow ${JSON.stringify(metrics)}`)
      assert.ok(
        metrics.composeHorizontalOverflow <= 1,
        `${theme}@${vp.name}: compose pre horizontal overflow ${JSON.stringify(metrics)}`,
      )
      assert.ok(
        metrics.hintHorizontalOverflow <= 1,
        `${theme}@${vp.name}: hint horizontal overflow ${JSON.stringify(metrics)}`,
      )
      if (vp.name === '1440') {
        assert.ok(
          metrics.composeVerticalOverflow <= 1,
          `${theme}@1440: Compose block should fit without vertical scroll, got ${JSON.stringify(metrics)}`,
        )
      }
      assert.equal(metrics.shortMaxHeight, '180px')
      assert.equal(metrics.composeMaxHeight, '360px')
      assert.equal(metrics.hintBorderTopWidth, '1px')
      assert.equal(metrics.hintFontSize, '13px')
      assert.equal(metrics.hintPaddingLeft, '12px')
      assert.equal(metrics.prePaddingLeft, '12px')
      assert.equal(metrics.headerPaddingLeft, '12px')
      assert.equal(metrics.stepCount, 3)
      assert.deepEqual(metrics.stepTexts, [
        '保存为 docker-compose.agent.yml，权限设为 600',
        '启动：docker compose -f docker-compose.agent.yml up -d',
        '设备上线后，删除 ZFRP_ENROLL_CODE 一行，再次执行上面的启动命令（会自动重建容器）；保留 ./agent-data 目录',
      ])
      assert.ok(metrics.codeCount >= 5)

      // 3) Check axe-core color-contrast & serious/critical inside modal (excluding Naive UI NCard header role="heading" without aria-level)
      const axe = await new AxeBuilder({ page }).include('.n-modal').analyze()
      const unexpected = axe.violations.filter((v) => {
        if (v.impact !== 'serious' && v.impact !== 'critical') return false
        if (v.id === 'aria-required-attr') {
          return v.nodes.some(
            (n) =>
              !(
                /\.n-card-header(__main)?(\[role="heading"\])?/.test(n.target.join(' ')) &&
                /class="[^"]*\bn-card-header(__main)?\b/.test(n.html) &&
                /role="heading"/.test(n.html)
              ),
          )
        }
        return true
      })
      assert.equal(unexpected.length, 0, `${theme}@${vp.name} axe errors: ${JSON.stringify(unexpected, null, 2)}`)

      if (screenshotDir) {
        await page.screenshot({
          path: path.join(screenshotDir, `enroll-compose-${vp.name}-${theme}.png`),
          fullPage: true,
        })
        if (vp.name === '360') {
          await page.locator('.cmd-hint').scrollIntoViewIfNeeded()
          await page.waitForTimeout(80)
          await page.screenshot({
            path: path.join(screenshotDir, `enroll-compose-${vp.name}-hint-${theme}.png`),
            fullPage: true,
          })
        }
      }

      await ctx.close()
      console.log(`✓ ${theme} @ ${vp.name}px verified`)
    }
  }

  // 超长注册码用例：验证 360px / 1440px 不撑破弹窗且复制内容一致
  setVariant('long')
  for (const vp of [
    { name: '1440', width: 1440, height: 900 },
    { name: '360', width: 360, height: 780 },
  ]) {
    const ctx = await browser.newContext({
      viewport: { width: vp.width, height: vp.height },
      permissions: ['clipboard-read', 'clipboard-write'],
    })
    const page = await ctx.newPage()
    await page.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
    await page.getByRole('button', { name: /创建注册码/ }).first().click()
    await page.getByPlaceholder('例如：香港公网机 / 公司 NAS').fill('long-code-node')
    await page.getByRole('button', { name: '生成注册码与安装命令' }).click()
    await page.getByText('Docker Compose 示例（已填入面板地址和注册码）').waitFor({
      state: 'visible',
      timeout: 8000,
    })
    await page.getByRole('button', { name: '复制 Compose' }).click()
    assert.equal(await page.evaluate(() => navigator.clipboard.readText()), LONG_COMPOSE)
    const overflow = await page.evaluate(() => {
      const modal = document.querySelector('.n-modal[role="dialog"]')
      const pre = document.querySelector('.cmd-pre--compose')
      return {
        modalOverflow: modal ? modal.scrollWidth - modal.clientWidth : 999,
        preHorizontalOverflow: pre ? pre.scrollWidth - pre.clientWidth : 999,
        docOverflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
      }
    })
    assert.ok(overflow.modalOverflow <= 1, `long code @${vp.name}: modal overflow ${JSON.stringify(overflow)}`)
    assert.ok(overflow.preHorizontalOverflow <= 1, `long code @${vp.name}: pre overflow ${JSON.stringify(overflow)}`)
    assert.ok(overflow.docOverflow <= 1, `long code @${vp.name}: doc overflow ${JSON.stringify(overflow)}`)
    await ctx.close()
    console.log(`✓ long enrollment code @ ${vp.name}px verified`)
  }
  console.log('ALL_ENROLL_COMPOSE_TESTS_PASSED')
} finally {
  await browser.close()
  server.close()
}
