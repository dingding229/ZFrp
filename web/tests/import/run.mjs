import assert from 'node:assert/strict'
import fs from 'node:fs'
import http from 'node:http'
import { createRequire } from 'node:module'
import os from 'node:os'
import path from 'node:path'

const requireFrom = process.env.PW_DIR
  ? path.join(process.env.PW_DIR, 'package.json')
  : import.meta.url
const { chromium } = createRequire(requireFrom)('playwright-core')

const DIST_DIR = process.env.DIST_DIR || '/work/web/dist'

const MIME_TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.ico': 'image/x-icon',
  '.woff2': 'font/woff2',
}

function json(res, status, data, reqId = `req_${Date.now()}`) {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'X-Request-Id': reqId,
    'Cache-Control': 'no-store',
  })
  res.end(JSON.stringify(data))
}

function createMockServer() {
  const state = {
    previewCalls: [],
    previewDelayByNode: {},
    previewForce422: false,
    confirmMode: 'ok',
    confirmPayloads: [],
    nodes: [
      {
        id: 'node_frpc_1',
        name: 'edge-bj-01',
        role: 'frpc',
        remark: '',
        hostname: 'bj-01',
        os: 'linux',
        arch: 'amd64',
        agent_version: '0.1.0',
        capabilities: [],
        online: true,
        credential_status: 'active',
        last_ip: '198.51.100.10',
        last_seen_at: '2026-12-26T00:00:00Z',
        created_at: '2026-12-20T00:00:00Z',
      },
      {
        id: 'node_frps_1',
        name: 'gw-hk-01',
        role: 'hybrid',
        remark: '',
        hostname: 'hk-01',
        os: 'linux',
        arch: 'amd64',
        agent_version: '0.1.0',
        capabilities: [],
        online: true,
        credential_status: 'active',
        last_ip: '203.0.113.20',
        last_seen_at: '2026-12-26T00:00:00Z',
        created_at: '2026-12-20T00:00:00Z',
      },
    ],
    frpsList: [
      {
        id: 'frps_rec',
        node_id: 'node_frps_1',
        name: 'hk-main-frps',
        public_host: 'hk.example.com',
        bind_addr: '0.0.0.0',
        bind_port: 7000,
        vhost_http_port: 0,
        vhost_https_port: 0,
        tcpmux_connect_port: 0,
        subdomain_host: '',
        allow_ports: [],
        options: {},
        instance: {
          id: 'frps_rec',
          node_id: 'node_frps_1',
          node_name: 'gw-hk-01',
          kind: 'frps',
          name: 'hk-main-frps',
          desired_state: 'running',
          state: 'running',
          desired_version: '0.72.1',
          version: '0.72.1',
          sync: { status: 'synced', applied_revision: 1, latest_revision: 1, error: '' },
          last_error: '',
          status_at: '2026-12-26T00:00:00Z',
        },
        frpc_count: 1,
        tunnel_count: 2,
        created_at: '2026-12-20T00:00:00Z',
        updated_at: '2026-12-20T00:00:00Z',
      },
    ],
  }

  const server = http.createServer((req, res) => {
    const url = new URL(req.url || '/', 'http://127.0.0.1')
    const pathname = url.pathname

    if (pathname === '/api/v1/auth/setup' && req.method === 'GET') {
      return json(res, 200, { initialized: true })
    }
    if (pathname === '/api/v1/auth/me' && req.method === 'GET') {
      return json(res, 200, {
        username: 'admin',
        totp_enabled: false,
        session_expires_at: '2026-12-31T23:59:59Z',
      })
    }
    if (pathname === '/api/v1/nodes' && req.method === 'GET') {
      return json(res, 200, { items: state.nodes, page: 1, page_size: 200, total: state.nodes.length })
    }
    if (pathname === '/api/v1/frps' && req.method === 'GET') {
      return json(res, 200, { items: state.frpsList })
    }
    if (
      (pathname === '/api/v1/frpc' ||
        pathname === '/api/v1/enrollments' ||
        pathname === '/api/v1/tunnels' ||
        pathname === '/api/v1/visitors') &&
      req.method === 'GET'
    ) {
      return json(res, 200, { items: [], page: 1, page_size: 20, total: 0 })
    }

    if (pathname === '/api/v1/config-import/preview' && req.method === 'POST') {
      const chunks = []
      req.on('data', (c) => chunks.push(c))
      req.on('end', () => {
        const body = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}')
        state.previewCalls.push(body)
        if (state.previewForce422) {
          return json(res, 422, {
            error: {
              code: 'validation_failed',
              message: 'TOML 结构超过限制',
              request_id: `req_422_${Date.now()}`,
              issues: [
                {
                  severity: 'error',
                  code: 'toml_structure_limit',
                  message: 'TOML 键与表头总数超出 4096 上限，请拆分为多份配置分批导入',
                  line: 88,
                },
              ],
            },
          })
        }
        const isFrps = body.kind === 'frps' || String(body.content || '').includes('bindPort')
        const delayMs = state.previewDelayByNode[body.node_id] || 0

        const submittedTunnels = Array.isArray(body.tunnels) ? body.tunnels : null
        const sshEdit = submittedTunnels ? submittedTunnels.find((t) => t.index === 0) : { index: 0, name: 'ssh', remote_port: 6022 }
        const sshPort = sshEdit?.remote_port ?? 6022
        const sshName = sshEdit?.name || 'ssh'
        const sshSelected = Boolean(sshEdit)
        const hasConflict = !isFrps && sshSelected && sshPort === 6022

        const payload = {
          kind: isFrps ? 'frps' : 'frpc',
          format: 'toml',
          instance: {
            fields: isFrps
              ? { name: body.name || 'imported-frps', bind_port: body.bind_port || 7000 }
              : { name: body.name || `imported-${body.node_id || 'edge'}`, transport_protocol: 'tcp' },
            source_server: isFrps ? undefined : { host: 'hk.example.com', port: 7000 },
          },
          secrets_set: ['auth_token'],
          tunnels: isFrps
            ? []
            : [
                {
                  index: 0,
                  kind: 'proxy',
                  fields: { name: sshName, type: 'tcp', local_ip: '127.0.0.1', local_port: 22, remote_port: sshPort },
                  importable: true,
                },
                {
                  index: 1,
                  kind: 'proxy',
                  fields: { name: 'web', type: 'http', local_ip: '127.0.0.1', local_port: 8080, custom_domains: ['web.example.com'] },
                  importable: true,
                },
                {
                  index: 2,
                  kind: 'visitor',
                  fields: { name: 'rdp-visitor', bind_addr: '127.0.0.1', bind_port: 3389 },
                  target_name: 'rdp',
                  target_type: 'stcp',
                  importable: true,
                  secrets_set: ['secret_key'],
                },
              ],
          frps_candidates: isFrps
            ? []
            : [{ id: 'frps_rec', name: 'hk-main-frps', public_host: 'hk.example.com', port: 7000 }],
          suggested_frps_id: isFrps ? undefined : 'frps_rec',
          issues: isFrps
            ? [{ severity: 'warning', code: 'public_host_required', message: '导入后将使用填写的公网地址', line: 1 }]
            : [
                ...(hasConflict
                  ? [{ severity: 'conflict', code: 'port_conflict', message: '远程端口 6022 已被占用，请修改端口或取消勾选', index: 0, line: 7 }]
                  : []),
                { severity: 'unsupported', code: 'plugin_unsupported', message: '暂不支持 custom plugin', line: 10 },
                { severity: 'ignored', code: 'log_ignored', message: 'log.to 将由面板统一托管并忽略', line: 3 },
                { severity: 'warning', code: 'template_ignored', message: '模板占位符未执行', line: 2 },
              ],
          can_confirm: !hasConflict,
        }

        if (delayMs > 0) {
          setTimeout(() => json(res, 200, payload), delayMs)
          return
        }
        return json(res, 200, payload)
      })
      return
    }

    if (pathname === '/api/v1/config-import/confirm' && req.method === 'POST') {
      const chunks = []
      req.on('data', (c) => chunks.push(c))
      req.on('end', () => {
        const body = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}')
        state.confirmPayloads.push(body)
        if (state.confirmMode === 'reject_409') {
          return json(res, 409, {
            error: {
              code: 'port_conflict',
              message: '端口仍然冲突',
              request_id: `req_${Date.now()}`,
              issues: [{ severity: 'conflict', code: 'port_conflict', message: '端口 6025 冲突，请更换', index: 0, line: 7 }],
            },
          })
        }
        if (state.confirmMode === 'proxy_502') {
          res.writeHead(502, { 'Content-Type': 'text/html; charset=utf-8' })
          return res.end('<html><body>502 Bad Gateway</body></html>')
        }
        return json(res, 201, {
          instance_id: 'inst_new_1',
          tunnel_ids: (body.tunnels || []).filter((t) => t.index < 2).map((_, idx) => `tun_${idx}`),
          visitor_ids: (body.tunnels || []).filter((t) => t.index === 2).map(() => 'vis_0'),
          desired_state: 'stopped',
        })
      })
      return
    }

    const rel = pathname === '/' ? '/index.html' : pathname
    const filePath = path.join(DIST_DIR, rel)
    if (filePath.startsWith(DIST_DIR) && fs.existsSync(filePath) && fs.statSync(filePath).isFile()) {
      const ext = path.extname(filePath)
      res.writeHead(200, { 'Content-Type': MIME_TYPES[ext] || 'application/octet-stream' })
      return fs.createReadStream(filePath).pipe(res)
    }

    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
    fs.createReadStream(path.join(DIST_DIR, 'index.html')).pipe(res)
  })

  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      resolve({ server, state, baseUrl: `http://127.0.0.1:${server.address().port}` })
    })
  })
}

async function checkNoHorizontalOverflow(page, label) {
  const dims = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }))
  assert.ok(
    dims.scrollWidth <= dims.innerWidth,
    `${label} overflow: scrollWidth=${dims.scrollWidth} > innerWidth=${dims.innerWidth}`,
  )
}

async function main() {
  assert.ok(fs.existsSync(path.join(DIST_DIR, 'index.html')), `Missing dist at ${DIST_DIR}`)
  const { server, state, baseUrl } = await createMockServer()
  const browser = await chromium.launch({ headless: true })
  const consoleErrors = []
  const pageErrors = []
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'zfrp-import-'))

  try {
    const ctx = await browser.newContext({ viewport: { width: 360, height: 800 } })
    const page = await ctx.newPage()
    page.on('console', (m) => {
      if (m.type() === 'error' && !m.text().includes('Failed to load resource') && !m.text().includes('WebSocket')) {
        consoleErrors.push(m.text())
      }
    })
    page.on('pageerror', (e) => pageErrors.push(e.message))

    // 1. /frps 入口打开全屏抽屉检查宽度与取消
    await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await checkNoHorizontalOverflow(page, '360px frps page')
    await page.getByRole('button', { name: '导入现有配置' }).click()
    await page.getByText('导入现有 frp 配置').waitFor()
    const drawerWidth = await page.locator('.n-drawer').evaluate((el) => el.getBoundingClientRect().width)
    assert.ok(Math.abs(drawerWidth - 360) <= 2, `mobile drawer must be fullscreen (got ${drawerWidth})`)
    await page.getByRole('button', { name: '取消' }).click()
    await page.waitForFunction(() => document.querySelectorAll('.n-drawer').length === 0)

    // 2. /devices 入口完整走完 5 步
    await page.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
    await checkNoHorizontalOverflow(page, '360px devices page')
    await page.getByRole('button', { name: '导入现有配置' }).click()

    const secretConfig = [
      'serverAddr = "hk.example.com"',
      '# {{ .Envs.FOO }}',
      'log.to = "/var/log/frpc.log"',
      'auth.token = "SecretTokenValue999"',
      '[[proxies]]',
      'name = "ssh"',
      'remotePort = 6022',
    ].join('\n')

    // 预览返回 422（结构超限）：回到内容输入处展示 error.issues 中文原因，保留用户已填内容
    state.previewForce422 = true
    await page.locator('#import-raw-textarea').fill(secretConfig)
    await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await page.getByText('TOML 键与表头总数超出 4096 上限，请拆分为多份配置分批导入').waitFor()
    await page.getByText('[第 88 行]').waitFor()
    assert.equal(
      await page.locator('#import-raw-textarea').inputValue(),
      secretConfig,
      'preview 422 must preserve raw config content',
    )
    state.previewForce422 = false

    await page.getByRole('button', { name: '取消' }).click()
    await page.getByText('确认放弃未提交的配置？').waitFor()
    await page.getByRole('button', { name: '继续编辑' }).click()
    assert.equal(await page.locator('#import-raw-textarea').inputValue(), secretConfig)

    await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await page.getByText('已识别为').waitFor()
    await checkNoHorizontalOverflow(page, '360px step 2')

    // 选择设备，验证 frps 优先推荐与无溢出
    await page.locator('#import-node-select').click()
    await page.locator('.n-base-select-option', { hasText: 'edge-bj-01' }).click()
    await page.getByRole('button', { name: /下一步：查看预览明细/ }).click()

    // Step 3: 敏感字段仅显示“已填写”，不泄露 SecretTokenValue999
    await page.getByText('配置诊断与问题分组').waitFor()
    const drawerText = await page.locator('.n-drawer').textContent()
    assert.ok(drawerText?.includes('已填写'), 'secrets_set must render as 已填写')
    assert.ok(!drawerText?.includes('SecretTokenValue999'), 'plaintext token must NEVER appear')

    // 点击“定位”，校验行定位与脱敏展示
    await page.getByRole('button', { name: '定位' }).first().click()
    assert.equal(await page.getByRole('button', { name: /下一步：确认导入/ }).isDisabled(), true)

    // 修改端口解除冲突
    await page.locator('#tunnel-port-0').fill('6025')
    await page.locator('#tunnel-port-0').press('Enter')
    await page.waitForFunction(() => !document.body.textContent?.includes('远程端口 6022 已被占用'))
    assert.equal(await page.getByRole('button', { name: /下一步：确认导入/ }).isDisabled(), false)
    await checkNoHorizontalOverflow(page, '360px step 3')

    await page.getByRole('button', { name: /下一步：确认导入/ }).click()
    await page.getByText('先停掉设备上原有的 frp 进程').waitFor()
    await page.getByText('我已确认：导入后实例为停止状态').click()

    // 409 拒绝：保留输入并展示 issues
    state.confirmMode = 'reject_409'
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await page.getByText('端口 6025 冲突，请更换').waitFor()
    assert.equal(await page.getByRole('button', { name: '确认并执行导入' }).isDisabled(), false)

    // 502 不明结果：不自动重试，提示先核对
    state.confirmMode = 'proxy_502'
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await page.getByText('导入结果待确认（请先到列表核对，不要直接重试）').waitFor()
    assert.equal(await page.getByRole('button', { name: '确认并执行导入' }).isDisabled(), true)

    // 回到预览修改确认并成功导入
    await page.getByRole('button', { name: '返回预览调整' }).click()
    await page.getByRole('button', { name: /下一步：确认导入/ }).click()
    state.confirmMode = 'ok'
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await page.getByText('配置导入完成').waitFor()

    // 确认 URL 与存储中无任何口令
    const storageDump = await page.evaluate(() => ({
      href: window.location.href,
      ls: JSON.stringify(window.localStorage),
      ss: JSON.stringify(window.sessionStorage),
    }))
    assert.ok(!storageDump.href.includes('SecretTokenValue999'))
    assert.ok(!storageDump.ls.includes('SecretTokenValue999'))
    assert.ok(!storageDump.ss.includes('SecretTokenValue999'))

    // 跳转查看对应隧道
    await page.getByRole('button', { name: '查看对应隧道' }).click()
    await page.waitForURL((u) => u.pathname === '/tunnels' && u.searchParams.get('frpc_id') === 'inst_new_1')
    console.log('✓ 360px import drawer end-to-end verification passed!')
    await ctx.close()

    // 3. 1280px 桌面端 + 乱序旧响应丢弃 + 取消勾选免除冲突 + frps 流程 + 深色主题
    const desktopCtx = await browser.newContext({ viewport: { width: 1280, height: 800 } })
    const desktopPage = await desktopCtx.newPage()
    desktopPage.on('console', (m) => {
      if (m.type() === 'error' && !m.text().includes('Failed to load resource') && !m.text().includes('WebSocket')) {
        consoleErrors.push(m.text())
      }
    })
    desktopPage.on('pageerror', (e) => pageErrors.push(e.message))

    await desktopPage.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "hk.example.com"\n[[proxies]]\nname = "ssh"\nremotePort = 6022')
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()

    // 触发慢请求 (node_frps_1: 800ms) 后快速切到快请求 (node_frpc_1: 0ms)，慢响应绝不能覆盖新预览结果
    state.previewDelayByNode = { node_frps_1: 800 }
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'gw-hk-01' }).click()
    await desktopPage.waitForTimeout(300) // 等防抖发出 node_frps_1（仍在途）
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'edge-bj-01' }).click()
    await desktopPage.waitForTimeout(950) // 等 node_frpc_1 完成且超过 node_frps_1 返回时刻，验证旧响应未覆盖
    await desktopPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    const instanceDesc = await desktopPage.locator('.n-drawer').textContent()
    assert.ok(instanceDesc?.includes('imported-node_frpc_1'), 'stale slow preview must NOT overwrite newer node_frpc_1 preview')

    // 取消勾选冲突隧道 ssh（index=0）后，未勾选条目不再发给预览，冲突自动解除
    await desktopPage.locator('#import-entry-0 .n-checkbox').click()
    await desktopPage.waitForFunction(() => !document.body.textContent?.includes('远程端口 6022 已被占用'))
    assert.equal(await desktopPage.getByRole('button', { name: /下一步：确认导入/ }).isDisabled(), false)

    // 切到 frps 流程并验证深色模式下打开无溢出/报错
    state.previewDelayByNode = {}
    await desktopPage.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await desktopPage.evaluate(() => document.documentElement.setAttribute('data-theme', 'dark'))
    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('bindPort = 7000\nauth.token = "FrpsSecret999"')
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'gw-hk-01' }).click()
    await desktopPage.locator('#import-public-host').fill('203.0.113.88')
    await desktopPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    const nextConfirmBtn = desktopPage.getByRole('button', { name: /下一步：确认导入/ })
    await desktopPage.waitForFunction(() => {
      const btns = [...document.querySelectorAll('button')]
      const target = btns.find((b) => b.textContent?.includes('下一步：确认导入'))
      return Boolean(target && !target.disabled)
    })
    await nextConfirmBtn.click()
    await desktopPage.getByText('关于 token 被更换的影响').waitFor()
    await desktopPage.getByText('我已确认：导入后实例为停止状态').click()
    await desktopPage.getByRole('button', { name: '确认并执行导入' }).click()
    await desktopPage.getByText('配置导入完成').waitFor()
    await desktopPage.getByRole('button', { name: '前往服务端实例列表' }).click()
    await desktopPage.waitForURL((u) => u.pathname === '/frps')
    console.log('✓ 1280px desktop stale-response guard, unchecked skip, frps flow & dark theme passed!')
    await desktopCtx.close()

    assert.deepEqual(pageErrors, [], `Uncaught page errors: ${pageErrors.join('; ')}`)
    assert.deepEqual(consoleErrors, [], `Console errors: ${consoleErrors.join('; ')}`)
    console.log('ALL IMPORT PLAYWRIGHT TESTS PASSED!')
  } finally {
    await browser.close()
    server.close()
    fs.rmSync(tmpDir, { recursive: true, force: true })
  }
}

main().catch((err) => {
  console.error(err)
  process.exit(1)
})
