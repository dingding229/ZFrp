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
  const extraNodes = Array.from({ length: 103 }, (_, idx) => ({
    id: `node_extra_${idx + 1}`,
    name: `extra-node-${String(idx + 1).padStart(3, '0')}`,
    role: 'frpc',
    remark: '',
    hostname: `host-${idx + 1}`,
    os: 'linux',
    arch: 'amd64',
    agent_version: '0.1.0',
    capabilities: [],
    online: false,
    credential_status: 'active',
    last_ip: '198.51.100.99',
    last_seen_at: '2026-12-20T00:00:00Z',
    created_at: '2026-12-20T00:00:00Z',
  }))

  const state = {
    previewCalls: [],
    previewDelayByNode: {},
    previewForce422: false,
    previewForce500: false,
    previewForceHang: false,
    nodesForceShortPage: false,
    frpsForce500: false,
    confirmMode: 'ok',
    confirmPayloads: [],
    nodeRequests: [],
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
      ...extraNodes,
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
      const pageRaw = Number(url.searchParams.get('page') || '1')
      const sizeRaw = Number(url.searchParams.get('page_size') || '20')
      state.nodeRequests.push({ page: pageRaw, page_size: sizeRaw })
      if (!Number.isInteger(pageRaw) || pageRaw < 1 || !Number.isInteger(sizeRaw) || sizeRaw < 1 || sizeRaw > 100) {
        return json(res, 422, {
          error: {
            code: 'validation_failed',
            message: '验证失败',
            request_id: `req_nodes_422_${Date.now()}`,
            fields: [{ field: 'page_size', message: '取值范围为 1 至 100' }],
          },
        })
      }
      const start = (pageRaw - 1) * sizeRaw
      if (state.nodesForceShortPage && pageRaw === 1) {
        return json(res, 200, {
          items: state.nodes.slice(0, 50),
          page: pageRaw,
          page_size: sizeRaw,
          total: state.nodes.length,
        })
      }
      return json(res, 200, {
        items: state.nodes.slice(start, start + sizeRaw),
        page: pageRaw,
        page_size: sizeRaw,
        total: state.nodes.length,
      })
    }
    if (pathname === '/api/v1/frps' && req.method === 'GET') {
      if (state.frpsForce500) {
        return json(res, 500, {
          error: { code: 'internal_error', message: '模拟 frps 列表刷新失败', request_id: `req_frps_500_${Date.now()}` },
        })
      }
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

        if (state.previewForceHang) {
          return
        }
        if (state.previewForce500) {
          return json(res, 500, {
            error: { code: 'internal_error', message: '模拟预览服务故障', request_id: `req_500_${Date.now()}`, fields: [] },
          })
        }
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

        const content = String(body.content || '')
        if (content.includes('invalid_syntax_with_kind')) {
          return json(res, 200, {
            kind: 'frpc',
            format: 'toml',
            tunnels: [],
            issues: [{ severity: 'error', code: 'invalid_syntax', message: '第 2 行存在语法错误（带 kind 预览也应留在第 1 步）', line: 2 }],
            can_confirm: false,
          })
        }
        if (content.includes('invalid_syntax_unrecognized')) {
          return json(res, 200, {
            format: 'toml',
            tunnels: [],
            issues: [{ severity: 'error', code: 'syntax_error', message: '配置存在语法错误，未能识别配置类型', line: 1 }],
            can_confirm: false,
          })
        }

        const isFrps = body.kind === 'frps' || content.includes('bindPort')
        const fmt = content.includes('serverAddr:')
          ? 'yaml'
          : content.includes('[common]')
            ? 'ini'
            : 'toml'
        const delayMs = state.previewDelayByNode[body.node_id] || 0
        const submittedTunnels = Array.isArray(body.tunnels) ? body.tunnels : null

        // Config A vs Config B 区分
        const isConfigA = content.includes('ssh-old')
        const isConfigB = content.includes('new-x')

        if (isConfigA) {
          const isIniOverride = body.format === 'ini'
          const t0 = submittedTunnels ? submittedTunnels.find((t) => t.index === 0) : { index: 0, name: isIniOverride ? 'ssh-ini' : 'ssh-old', remote_port: 6011 }
          const t1 = submittedTunnels ? submittedTunnels.find((t) => t.index === 1) : { index: 1, name: isIniOverride ? 'web-ini' : 'web-old', remote_port: 6012 }
          return json(res, 200, {
            kind: 'frpc',
            format: isIniOverride ? 'ini' : 'toml',
            instance: { fields: { name: body.name || 'inst-A', transport_protocol: 'tcp' } },
            tunnels: [
              { index: 0, kind: 'proxy', fields: { name: t0?.name ?? (isIniOverride ? 'ssh-ini' : 'ssh-old'), type: 'tcp', local_ip: '127.0.0.1', local_port: 2001, remote_port: t0?.remote_port ?? 6011 }, importable: true },
              { index: 1, kind: 'proxy', fields: { name: t1?.name ?? (isIniOverride ? 'web-ini' : 'web-old'), type: 'tcp', local_ip: '127.0.0.1', local_port: 2002, remote_port: t1?.remote_port ?? 6012 }, importable: true },
            ],
            frps_candidates: [{ id: isIniOverride ? 'frps_newly_added' : 'frps_rec', name: isIniOverride ? 'fresh-sh-frps' : 'hk-main-frps', public_host: isIniOverride ? 'sh.example.com' : 'hk.example.com', port: isIniOverride ? 7100 : 7000 }],
            suggested_frps_id: isIniOverride ? 'frps_newly_added' : 'frps_rec',
            issues: [],
            can_confirm: true,
          })
        }

        if (isConfigB) {
          const t0 = submittedTunnels ? submittedTunnels.find((t) => t.index === 0) : { index: 0, name: 'new-x', remote_port: 6021 }
          const t1 = submittedTunnels ? submittedTunnels.find((t) => t.index === 1) : { index: 1, name: 'new-y', remote_port: 6022 }
          const tList = []
          if (t0) tList.push({ index: 0, kind: 'proxy', fields: { name: t0.name || 'new-x', type: 'tcp', local_ip: '127.0.0.1', local_port: 2001, remote_port: t0.remote_port ?? 6021 }, importable: true })
          else tList.push({ index: 0, kind: 'proxy', fields: { name: 'new-x', type: 'tcp', local_ip: '127.0.0.1', local_port: 2001, remote_port: 6021 }, importable: true })
          if (t1) tList.push({ index: 1, kind: 'proxy', fields: { name: t1.name || 'new-y', type: 'tcp', local_ip: '127.0.0.1', local_port: 2002, remote_port: t1.remote_port ?? 6022 }, importable: true })
          else tList.push({ index: 1, kind: 'proxy', fields: { name: 'new-y', type: 'tcp', local_ip: '127.0.0.1', local_port: 2002, remote_port: 6022 }, importable: true })
          return json(res, 200, {
            kind: 'frpc',
            format: 'toml',
            instance: { fields: { name: body.name || 'inst-B', transport_protocol: 'tcp' } },
            tunnels: tList,
            frps_candidates: [{ id: 'frps_rec', name: 'hk-main-frps', public_host: 'hk.example.com', port: 7000 }],
            suggested_frps_id: 'frps_rec',
            issues: [],
            can_confirm: true,
          })
        }

        const sshEdit = submittedTunnels ? submittedTunnels.find((t) => t.index === 0) : { index: 0, name: 'ssh', remote_port: 6022 }
        const sshPort = sshEdit?.remote_port ?? 6022
        const sshName = sshEdit?.name || 'ssh'
        const sshSelected = Boolean(sshEdit)
        const hasConflict = !isFrps && sshSelected && sshPort === 6022

        const issues = isFrps
          ? [
              { severity: 'warning', code: 'token_replaced', field: 'auth.token', message: '未提供符合面板要求的 token；将生成新 token，其他 frpc 均须更新', line: 2 },
              { severity: 'ignored', code: 'http_plugins_ignored', field: 'httpPlugins', message: 'HTTP 插件不导入' },
            ]
          : [
              ...(hasConflict
                ? [{ severity: 'conflict', code: 'port_conflict', message: '远程端口 6022 已被占用，请修改端口或取消勾选', index: 0, line: 7 }]
                : []),
              { severity: 'unsupported', code: 'plugin_unsupported', field: 'proxies[1].plugin', message: '暂不支持 custom plugin', line: 10 },
              { severity: 'ignored', code: 'log_ignored', field: 'log.to', message: 'log.to 将由面板统一托管并忽略', line: 3 },
              { severity: 'warning', code: 'token_changed', field: 'auth.token', message: '配置的 token 与所选 frps 不同；使用面板保存的 token', line: 4 },
            ]

        const payload = {
          kind: isFrps ? 'frps' : 'frpc',
          format: fmt,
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
                  secrets_set: ['http_password', 'lb_group_key'],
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
                {
                  index: 3,
                  kind: 'visitor',
                  fields: { name: 'unsupported-xtcp', bind_addr: '127.0.0.1', bind_port: 4000 },
                  target_name: 'p2p',
                  target_type: 'xtcp',
                  importable: false,
                },
              ],
          frps_candidates: isFrps
            ? []
            : [{ id: 'frps_rec', name: 'hk-main-frps', public_host: 'hk.example.com', port: 7000 }],
          suggested_frps_id: isFrps ? undefined : 'frps_rec',
          issues,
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
        if (state.confirmMode === 'reject_already_connected') {
          return json(res, 409, {
            error: {
              code: 'already_connected',
              message: '导入未保存',
              request_id: `req_${Date.now()}`,
              issues: [
                { severity: 'conflict', code: 'already_connected', message: '与面板现有配置或本次选择冲突，请调整对应字段' },
                { severity: 'warning', code: 'token_changed', message: '配置的 token 与所选 frps 不同；使用面板保存的 token' },
              ],
            },
          })
        }
        if (state.confirmMode === 'hang') {
          return
        }
        if (state.confirmMode === 'malformed_200_error') {
          return json(res, 200, {
            error: {
              code: 'unexpected_200',
              message: '非契约 200 错误响应',
              request_id: `req_200_err_${Date.now()}`,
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

    // 1. /frps 入口打开全屏抽屉检查宽度，且校验分页加载所有 105 个节点（page_size=100 逐页拉取）
    await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await checkNoHorizontalOverflow(page, '360px frps page')
    await page.getByRole('button', { name: '导入现有配置' }).click()
    await page.getByText('导入现有 frp 配置').waitFor()
    const drawerWidth = await page.locator('.n-drawer').evaluate((el) => el.getBoundingClientRect().width)
    assert.ok(Math.abs(drawerWidth - 360) <= 2, `mobile drawer must be fullscreen (got ${drawerWidth})`)
    assert.ok(
      state.nodeRequests.every((r) => r.page_size === 100),
      `all /nodes queries must use page_size=100, got ${JSON.stringify(state.nodeRequests)}`,
    )
    assert.ok(
      state.nodeRequests.some((r) => r.page === 1) && state.nodeRequests.some((r) => r.page === 2),
      'must paginate /nodes page 1 & page 2 for 105 items',
    )
    await page.getByRole('button', { name: '取消' }).click()
    await page.waitForFunction(() => document.querySelectorAll('.n-drawer').length === 0)

    // 2. /devices 入口：测试预览 422 保留输入、第 1 步语法错误、多格式脱敏无明文片段、建议 1-9 与完整导入
    await page.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
    await checkNoHorizontalOverflow(page, '360px devices page')
    await page.getByRole('button', { name: '导入现有配置' }).click()

    const secretConfigToml = [
      'serverAddr = "hk.example.com"',
      '# {{ .Envs.FOO }}',
      'log.to = "/var/log/frpc.log"',
      'auth.token = "TomlPlainSecret999"',
      '[[proxies]]',
      'name = "ssh"',
      'remotePort = 6022',
      'secretKey = "TomlSecretKey999"',
    ].join('\n')

    // 2A) 预览返回 422（结构超限）
    state.previewForce422 = true
    await page.locator('#import-raw-textarea').fill(secretConfigToml)
    await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await page.getByText('TOML 键与表头总数超出 4096 上限，请拆分为多份配置分批导入').waitFor()
    await page.getByText('[第 88 行]').waitFor()
    assert.equal(await page.locator('#import-raw-textarea').inputValue(), secretConfigToml)
    state.previewForce422 = false

    // 2B) 第 1 步遇到未能识别类型或“带 kind 但含语法错误”时，都必须留在第 1 步展示错误
    await page.locator('#import-raw-textarea').fill('invalid_syntax_unrecognized = true')
    await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await page.getByText('配置存在语法错误，未能识别配置类型').waitFor()
    assert.equal(await page.locator('#import-raw-textarea').count(), 1, 'must remain on step 1 on syntax error')

    await page.locator('#import-raw-textarea').fill('invalid_syntax_with_kind = true')
    await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await page.getByText('第 2 行存在语法错误（带 kind 预览也应留在第 1 步）').waitFor()
    assert.equal(await page.locator('#import-raw-textarea').count(), 1, 'must remain on step 1 when preview has syntax error even with kind')

    // 2C) 校验 YAML、INI、TOML 三种格式在界面及定位中均不露出明文密钥
    for (const [cfg, plainSecrets] of [
      ['serverAddr: "hk.example.com"\nauth:\n  token: "YamlTokenSecret999"\nproxies:\n- name: "y1"\n  secretKey: "YamlSecretKey999"\n  loadBalancer:\n    groupKey: "YamlGroupSecret999"', ['YamlTokenSecret999', 'YamlSecretKey999', 'YamlGroupSecret999']],
      ['[common]\nserver_addr = hk.example.com\ntoken = IniTokenSecret999\n[web]\ntype = http\nhttp_pwd = IniHttpPwd999\ngroup_key = IniGroupKey999', ['IniTokenSecret999', 'IniHttpPwd999', 'IniGroupKey999']],
      [secretConfigToml, ['TomlPlainSecret999', 'TomlSecretKey999']],
    ]) {
      await page.locator('#import-raw-textarea').fill(cfg)
      await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
      await page.getByText('已识别为').waitFor()
      await page.locator('#import-node-select').click()
      await page.locator('.n-base-select-option', { hasText: 'edge-bj-01' }).click()
      await page.waitForFunction(() => {
        const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
        return Boolean(b && !b.disabled)
      })
      await page.getByRole('button', { name: /下一步：查看预览明细/ }).click()
      await page.getByText('配置诊断与问题分组').waitFor()
      await page.getByRole('button', { name: '定位' }).first().click()
      await page.locator('#import-locate-banner').waitFor()
      const fullDrawerText = await page.locator('.n-drawer').textContent()
      for (const secret of plainSecrets) {
        assert.ok(!fullDrawerText?.includes(secret), `plaintext secret "${secret}" leaked in UI!`)
      }
      if (!cfg.includes('TomlPlainSecret999')) {
        await page.getByRole('button', { name: '上一步' }).click()
        await page.getByRole('button', { name: '上一步' }).click()
      }
    }

    // 检查建议 2：标题“可导入 x / 共 y”与不可导入访问端标签
    await page.getByText('隧道列表（可导入 2 / 共 2）').waitFor()
    await page.getByText('访问端列表（可导入 1 / 共 2）').waitFor()
    await page.getByText('不可导入', { exact: true }).waitFor()

    // 检查建议 3 & 建议 1：清空名称报错拦截；清空 TCP 端口后等待预览完成提交，验证 remote_port 变为 0；预览失败禁用下一步
    await page.locator('#tunnel-name-0').fill('')
    await page.getByText('名称不能为空，请填写或取消勾选').waitFor()
    assert.equal(await page.getByRole('button', { name: /下一步：确认导入/ }).isDisabled(), true)
    await page.locator('#tunnel-name-0').fill('ssh-custom')

    // 预览失败时禁用下一步
    state.previewForce500 = true
    await page.locator('#tunnel-port-0').fill('6025')
    await page.locator('#tunnel-port-0').press('Enter')
    await page.getByText('模拟预览服务故障').waitFor()
    assert.equal(await page.getByRole('button', { name: /下一步：确认导入/ }).isDisabled(), true)
    state.previewForce500 = false

    // 清空端口（TCP/UDP）-> 发送 remote_port: 0 自动分配（不保留 6022）
    await page.locator('#tunnel-port-0').fill('')
    await page.locator('#tunnel-port-0').press('Enter')
    await page.waitForFunction(() => !document.body.textContent?.includes('远程端口 6022 已被占用') && !document.body.textContent?.includes('模拟预览服务故障'))
    await page.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：确认导入'))
      return Boolean(b && !b.disabled)
    })
    await checkNoHorizontalOverflow(page, '360px step 3')

    await page.getByRole('button', { name: /下一步：确认导入/ }).click()
    await page.getByText('先停掉设备上原有的 frp 进程').waitFor()
    // 建议 5 & 2：frpc 提示“将改用面板保存的 token” + 未导入条目统计
    await page.getByText('将改用面板保存的 token：').waitFor()
    await page.getByText(/不会写入面板/).waitFor()
    await page.getByText('我已确认：导入后实例为停止状态').click()

    // 建议 4 & 8：409 already_connected 展示具体原因，且提醒分开展示
    state.confirmMode = 'reject_already_connected'
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await page.getByText(/该设备已连接所选 frps 服务端/).waitFor()
    await page.getByText('附加提醒与忽略项').waitFor()

    // 2D) HTTP 200 + 非契约错误结构：按结果不明处理，不抛控制台异常，不提前清空输入
    state.confirmMode = 'malformed_200_error'
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await page.getByText('导入结果待确认（请先到列表核对，不要直接重试）').waitFor()
    assert.equal(await page.getByRole('button', { name: '确认并执行导入' }).isDisabled(), true)
    assert.equal(await page.getByText('配置导入完成').count(), 0)
    await page.getByRole('button', { name: '已核对，没有创建' }).click()
    await page.getByRole('button', { name: '已核对没有创建，重新开始' }).click()
    assert.equal(await page.locator('#import-raw-textarea').inputValue(), secretConfigToml, 'inputs must remain preserved after uncertain 200 error')

    // 重新快速走到第 4 步，再测试 502 结果不明：返回/前进/切换不能解锁，只有明确“已核对，没有创建”可重新开始
    await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await page.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
      return Boolean(b && !b.disabled)
    })
    await page.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    await page.locator('#tunnel-name-0').fill('ssh-custom')
    await page.locator('#tunnel-port-0').fill('')
    await page.locator('#tunnel-port-0').press('Enter')
    await page.waitForFunction(() => !document.body.textContent?.includes('远程端口 6022 已被占用'))
    await page.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：确认导入'))
      return Boolean(b && !b.disabled)
    })
    await page.getByRole('button', { name: /下一步：确认导入/ }).click()
    await page.getByText('我已确认：导入后实例为停止状态').click()

    state.confirmMode = 'proxy_502'
    const postsBefore502 = state.confirmPayloads.length
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await page.getByText('导入结果待确认（请先到列表核对，不要直接重试）').waitFor()
    assert.equal(state.confirmPayloads.length, postsBefore502 + 1)
    assert.equal(await page.getByRole('button', { name: '确认并执行导入' }).isDisabled(), true)

    // 离开核对确认提示可取消并保留当前输入
    await page.getByRole('button', { name: '前往隧道列表核对' }).click()
    await page.getByText('结果待确认：离开前请确认是否保留当前输入').waitFor()
    await page.getByRole('button', { name: '保留输入并留在当前页' }).click()

    // 关键验证：返回预览调整 -> 返回上一步 -> 再前进到第 4 步，提交按钮仍必须保持锁定，绝不会发送第二次 POST
    await page.getByRole('button', { name: '返回预览调整' }).click()
    await page.getByRole('button', { name: /下一步：确认导入/ }).click()
    await page.getByText('导入结果待确认（请先到列表核对，不要直接重试）').waitFor()
    assert.equal(await page.getByRole('button', { name: '确认并执行导入' }).isDisabled(), true, 'returning to step 3 and advancing to step 4 must NOT unlock submit after 502')
    assert.equal(state.confirmPayloads.length, postsBefore502 + 1)

    // 点击“已核对，没有创建”明确解锁后，重新走完流程并验证 remote_port: 0
    await page.getByRole('button', { name: '已核对，没有创建' }).click()
    await page.getByRole('button', { name: '已核对没有创建，重新开始' }).click()
    await page.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await page.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
      return Boolean(b && !b.disabled)
    })
    await page.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    await page.locator('#tunnel-name-0').fill('ssh-custom')
    await page.locator('#tunnel-port-0').fill('')
    await page.locator('#tunnel-port-0').press('Enter')
    await page.waitForFunction(() => !document.body.textContent?.includes('远程端口 6022 已被占用'))
    await page.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：确认导入'))
      return Boolean(b && !b.disabled)
    })
    await page.getByRole('button', { name: /下一步：确认导入/ }).click()
    await page.getByText('我已确认：导入后实例为停止状态').click()
    state.confirmMode = 'ok'
    await page.getByRole('button', { name: '确认并执行导入' }).click()
    await page.getByText('配置导入完成').waitFor()
    const lastConfirm = state.confirmPayloads.at(-1)
    assert.equal(lastConfirm?.tunnels?.find((t) => t.index === 0)?.remote_port, 0, 'cleared tcp remote_port must send 0')
    assert.equal(lastConfirm?.tunnels?.find((t) => t.index === 0)?.name, 'ssh-custom')

    const storageDump = await page.evaluate(() => ({
      href: window.location.href,
      ls: JSON.stringify(window.localStorage),
      ss: JSON.stringify(window.sessionStorage),
    }))
    assert.ok(!storageDump.href.includes('TomlPlainSecret999'))
    assert.ok(!storageDump.ls.includes('TomlPlainSecret999'))
    assert.ok(!storageDump.ss.includes('TomlPlainSecret999'))

    await page.getByRole('button', { name: '查看对应隧道' }).click()
    await page.waitForURL((u) => u.pathname === '/tunnels' && u.searchParams.get('frpc_id') === 'inst_new_1')
    console.log('✓ 360px comprehensive import + uncertain lock tests passed!')
    await ctx.close()

    // 3. 桌面与平板（1440px / 768px）：A->B 清理勾选、第 2 步改格式、文件读取竞态、设备分页不完整提示与 frps 刷新清旧选项
    const desktopCtx = await browser.newContext({ viewport: { width: 1440, height: 900 } })
    const desktopPage = await desktopCtx.newPage()
    desktopPage.on('console', (m) => {
      if (m.type() === 'error' && !m.text().includes('Failed to load resource') && !m.text().includes('WebSocket')) {
        consoleErrors.push(m.text())
      }
    })
    desktopPage.on('pageerror', (e) => pageErrors.push(e.message))

    // 3A) 1440px & 768px 视口不溢出 + 取消勾选 A 后第 2 步改格式 + 换贴 B 恢复默认勾选
    await desktopPage.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
    await checkNoHorizontalOverflow(desktopPage, '1440px devices page')
    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "hk.example.com"\n[[proxies]]\nname = "ssh-old"\nremotePort = 6011\n[[proxies]]\nname = "web-old"\nremotePort = 6012')
    await checkNoHorizontalOverflow(desktopPage, '1440px step 1')
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'edge-bj-01' }).click()
    await desktopPage.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
      return Boolean(b && !b.disabled)
    })
    await checkNoHorizontalOverflow(desktopPage, '1440px step 2')
    await desktopPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()

    // 取消勾选 A 的第 0 条，并改名第 1 条
    await desktopPage.locator('#import-entry-0 .n-checkbox').click()
    await desktopPage.locator('#tunnel-name-1').fill('renamed-old-A-1')
    await desktopPage.locator('#tunnel-port-1').fill('6099')
    await desktopPage.locator('#tunnel-port-1').press('Enter')
    await desktopPage.waitForTimeout(320)

    // 先回第 2 步切换格式（auto -> ini）：必须清除 A 的修改、恢复第 0 条勾选、且更新推荐 frps
    await desktopPage.getByRole('button', { name: '上一步' }).click()
    state.frpsList.push({
      ...state.frpsList[0],
      id: 'frps_newly_added',
      name: 'fresh-sh-frps',
      public_host: 'sh.example.com',
      bind_port: 7100,
    })
    await desktopPage.locator('[aria-label="配置格式"]').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'INI' }).click()
    await desktopPage.waitForTimeout(350)
    await desktopPage.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
      return Boolean(b && !b.disabled)
    })
    await desktopPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    assert.equal(await desktopPage.locator('#tunnel-name-0').inputValue(), 'ssh-ini')
    assert.equal(await desktopPage.locator('#import-entry-0 .n-checkbox').getAttribute('aria-checked'), 'true', 'step 2 format override must reset unchecked state')

    // 切换到 768px 检查第 3 步不溢出，然后再取消勾选并回第 1 步换贴配置 B，断言 B 默认全选且无 A 编辑
    await desktopPage.setViewportSize({ width: 768, height: 1024 })
    await checkNoHorizontalOverflow(desktopPage, '768px step 3')
    await desktopPage.locator('#import-entry-0 .n-checkbox').click()
    await desktopPage.getByRole('button', { name: '上一步' }).click()
    await desktopPage.getByRole('button', { name: '上一步' }).click()
    await desktopPage.locator('#import-format-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: '自动识别' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "hk.example.com"\n[[proxies]]\nname = "new-x"\nremotePort = 6021\n[[proxies]]\nname = "new-y"\nremotePort = 6022')
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await desktopPage.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
      return Boolean(b && !b.disabled)
    })
    await desktopPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    assert.equal(await desktopPage.locator('#import-entry-0 .n-checkbox').getAttribute('aria-checked'), 'true', 'B tunnel 0 must restore checked default')
    assert.equal(await desktopPage.locator('#tunnel-name-0').inputValue(), 'new-x')
    assert.equal(await desktopPage.locator('#tunnel-name-1').inputValue(), 'new-y')
    await desktopPage.getByRole('button', { name: /下一步：确认导入/ }).click()
    await checkNoHorizontalOverflow(desktopPage, '768px step 4')
    await desktopPage.getByText('我已确认：导入后实例为停止状态').click()
    await desktopPage.getByRole('button', { name: '确认并执行导入' }).click()
    await desktopPage.getByText('配置导入完成').waitFor()
    const payloadB = state.confirmPayloads.at(-1)
    assert.equal(payloadB?.tunnels?.length, 2)
    assert.equal(payloadB?.tunnels?.[0]?.name, 'new-x')
    assert.equal(payloadB?.tunnels?.[1]?.name, 'new-y')
    assert.ok(!JSON.stringify(payloadB).includes('renamed-old-A'))
    await desktopPage.getByRole('button', { name: '关闭抽屉' }).click()
    await desktopPage.waitForFunction(() => document.querySelectorAll('.n-drawer').length === 0)
    await desktopPage.setViewportSize({ width: 1280, height: 800 })

    // 3B) 文件读取竞态与严格 UTF-8 解码测试：
    //   1) 读取期间禁止前进；改贴 C 后延迟的 B 完成不得覆盖 C
    //   2) 读取到一半关闭抽屉，关闭后延迟读取完成，重开抽屉不能复活带口令原文
    //   3) 非 UTF-8 文件必须明确拒绝，不静默替换成乱码
    await desktopPage.evaluate(() => {
      window.__origFileArrayBuffer = File.prototype.arrayBuffer
      window.__pendingFileResolvers = []
      File.prototype.arrayBuffer = function () {
        return new Promise((resolve, reject) => {
          window.__pendingFileResolvers.push({ resolve, reject })
        })
      }
    })

    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "hk.example.com"\n[[proxies]]\nname = "ssh-old"\nremotePort = 6011')
    await desktopPage.locator('input[type="file"]').setInputFiles({
      name: 'delayed-secret.toml',
      mimeType: 'text/plain',
      buffer: Buffer.from('placeholder'),
    })
    await desktopPage.getByText('正在读取所选配置文件内容').waitFor()
    assert.equal(await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).isDisabled(), true, 'file reading must block advancing')

    // 先测关闭抽屉后再完成读取：关闭 -> 触发延迟读取返回 -> 重开抽屉仍空白且无泄露口令
    await desktopPage.getByRole('button', { name: '取消' }).click()
    await desktopPage.getByRole('button', { name: '放弃并清空' }).click()
    await desktopPage.waitForFunction(() => document.querySelectorAll('.n-drawer').length === 0)
    await desktopPage.evaluate(() => {
      const r = window.__pendingFileResolvers.shift()
      r?.resolve(new TextEncoder().encode('bindPort = 7777\nauth.token = "FileSecretAfterClose999"').buffer)
    })
    await desktopPage.waitForTimeout(100)
    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    assert.equal(await desktopPage.locator('#import-raw-textarea').inputValue(), '', 'closed file read must not resurrect into drawer')
    assert.ok(!(await desktopPage.locator('.n-drawer').textContent())?.includes('FileSecretAfterClose999'))

    // 再测读取旧配置期间改贴 C 后延迟读取完成：丢弃延迟的 B
    await desktopPage.locator('input[type="file"]').setInputFiles({
      name: 'delayed-B.toml',
      mimeType: 'text/plain',
      buffer: Buffer.from('placeholder'),
    })
    await desktopPage.getByText('正在读取所选配置文件内容').waitFor()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "hk.example.com"\n[[proxies]]\nname = "new-x"\nremotePort = 6021')
    assert.equal(await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).isDisabled(), false)
    await desktopPage.evaluate(() => {
      const r = window.__pendingFileResolvers.shift()
      r?.resolve(new TextEncoder().encode('bindPort = 9999\nauth.token = "LateFileSecretB999"').buffer)
    })
    await desktopPage.waitForTimeout(100)
    assert.ok((await desktopPage.locator('#import-raw-textarea').inputValue()).includes('new-x'))
    assert.ok(!(await desktopPage.locator('#import-raw-textarea').inputValue()).includes('LateFileSecretB999'))

    await desktopPage.evaluate(() => {
      if (window.__origFileArrayBuffer) File.prototype.arrayBuffer = window.__origFileArrayBuffer
    })
    await desktopPage.locator('input[type="file"]').setInputFiles({
      name: 'gbk-invalid.toml',
      mimeType: 'text/plain',
      buffer: Buffer.from([0xd6, 0xd0, 0xce, 0xc4]),
    })
    await desktopPage.getByText(/文件不是有效的 UTF-8 编码/).waitFor()
    await desktopPage.getByRole('button', { name: '取消' }).click()
    await desktopPage.getByRole('button', { name: '放弃并清空' }).click()
    await desktopPage.waitForFunction(() => document.querySelectorAll('.n-drawer').length === 0)

    // 3C) 设备列表不完整提示可重试 + frps 刷新失败清掉旧选项 + 慢响应竞态保护
    state.nodesForceShortPage = true
    state.frpsForce500 = true
    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "sh.example.com"\n[[proxies]]\nname = "ssh"\nremotePort = 6022')
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await desktopPage.getByText(/设备列表未加载完整/).waitFor()
    await desktopPage.getByText(/模拟 frps 列表刷新失败/).waitFor()
    await desktopPage.locator('#import-frps-select').click()
    assert.equal(await desktopPage.locator('.n-base-select-option', { hasText: 'fresh-sh-frps' }).count(), 0, 'failed frps refresh must clear stale cached options')
    await desktopPage.locator('#import-frps-select').press('Escape')

    state.nodesForceShortPage = false
    state.frpsForce500 = false
    await desktopPage.getByRole('button', { name: '重试加载设备' }).click()
    await desktopPage.waitForFunction(() => !document.body.textContent?.includes('设备列表未加载完整'))
    await desktopPage.locator('#import-frps-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'fresh-sh-frps' }).waitFor()
    await desktopPage.locator('#import-frps-select').press('Escape')

    // 慢请求乱序保护
    state.previewDelayByNode = { node_frps_1: 800 }
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'gw-hk-01' }).click()
    await desktopPage.waitForTimeout(300)
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'edge-bj-01' }).click()
    await desktopPage.waitForTimeout(950)
    await desktopPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    const instanceDesc = await desktopPage.locator('.n-drawer').textContent()
    assert.ok(instanceDesc?.includes('imported-node_frpc_1'))

    // 3D) frps 流程 + token_replaced + 深色模式
    state.previewDelayByNode = {}
    await desktopPage.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
    await desktopPage.evaluate(() => document.documentElement.setAttribute('data-theme', 'dark'))
    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('bindPort = 7000\nauth.token = "short"')
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'gw-hk-01' }).click()
    await desktopPage.locator('#import-public-host').fill('203.0.113.88')
    await desktopPage.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
      return Boolean(b && !b.disabled)
    })
    await desktopPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    await desktopPage.getByRole('button', { name: /下一步：确认导入/ }).click()
    await desktopPage.getByText('将生成新 token：').waitFor()
    await desktopPage.getByText('我已确认：导入后实例为停止状态').click()
    await desktopPage.getByRole('button', { name: '确认并执行导入' }).click()
    await desktopPage.getByText('配置导入完成').waitFor()
    await desktopPage.getByRole('button', { name: '关闭抽屉' }).click()
    await desktopPage.waitForFunction(() => document.querySelectorAll('.n-drawer').length === 0)

    // 3E) /frps 入口保持 kind=auto 导入 frpc，手选 fresh-sh-frps 后回第 1 步改贴新 frpc，自动用同一 frps_id 补发预览
    await desktopPage.getByRole('button', { name: '导入现有配置' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "hk.example.com"\n[[proxies]]\nname = "ssh-old"\nremotePort = 6011')
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await desktopPage.locator('#import-node-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'edge-bj-01' }).click()
    await desktopPage.locator('#import-frps-select').click()
    await desktopPage.locator('.n-base-select-option', { hasText: 'fresh-sh-frps' }).click()
    await desktopPage.waitForTimeout(350)
    await desktopPage.getByRole('button', { name: '上一步' }).click()
    await desktopPage.locator('#import-raw-textarea').fill('serverAddr = "hk.example.com"\n[[proxies]]\nname = "new-x"\nremotePort = 6021')
    const previewCountBefore = state.previewCalls.length
    await desktopPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await desktopPage.waitForTimeout(400)
    const afterReconcileCalls = state.previewCalls.slice(previewCountBefore)
    assert.ok(
      afterReconcileCalls.some((c) => c.frps_id === 'frps_newly_added'),
      `expected auto-reconciled preview with manual frps_id, got ${JSON.stringify(afterReconcileCalls)}`,
    )
    await desktopCtx.close()

    // 4. 请求时限测试（注入时钟）：预览 30 秒超时可重试、确认 60 秒超时按结果不明处理
    const clockCtx = await browser.newContext({ viewport: { width: 1280, height: 800 } })
    const clockPage = await clockCtx.newPage()
    clockPage.on('pageerror', (e) => pageErrors.push(e.message))
    await clockPage.clock.install()
    await clockPage.goto(`${baseUrl}/devices`, { waitUntil: 'domcontentloaded' })
    await clockPage.clock.runFor(500)
    await clockPage.getByRole('button', { name: '导入现有配置' }).click()
    await clockPage.clock.runFor(500)

    state.previewForceHang = true
    await clockPage.locator('#import-raw-textarea').fill('bindPort = 7000')
    await clockPage.getByRole('button', { name: /下一步：选择目标设备/ }).click()
    await clockPage.clock.runFor(31000)
    await clockPage.getByText(/请求超时（30 秒）/).waitFor()
    state.previewForceHang = false
    await clockPage.getByRole('button', { name: '重试' }).click()
    await clockPage.clock.runFor(500)

    await clockPage.locator('#import-node-select').click()
    await clockPage.locator('.n-base-select-option', { hasText: 'gw-hk-01' }).click()
    await clockPage.locator('#import-public-host').fill('203.0.113.88')
    await clockPage.clock.runFor(400)
    await clockPage.waitForFunction(() => {
      const b = [...document.querySelectorAll('button')].find((el) => el.textContent?.includes('下一步：查看预览明细'))
      return Boolean(b && !b.disabled)
    })
    await clockPage.getByRole('button', { name: /下一步：查看预览明细/ }).click()
    await clockPage.getByRole('button', { name: /下一步：确认导入/ }).click()
    await clockPage.getByText('我已确认：导入后实例为停止状态').click()

    state.confirmMode = 'hang'
    await clockPage.getByRole('button', { name: '确认并执行导入' }).click()
    await clockPage.clock.runFor(61000)
    await clockPage.getByText('导入结果待确认（请先到列表核对，不要直接重试）').waitFor()
    assert.equal(await clockPage.getByRole('button', { name: '确认并执行导入' }).isDisabled(), true)
    console.log('✓ Timeout tests (30s preview retry & 60s confirm uncertain lock) passed!')
    await clockCtx.close()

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
