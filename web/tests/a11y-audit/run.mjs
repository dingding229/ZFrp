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

const MIME_TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
}

function json(res, status, data) {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
  })
  res.end(JSON.stringify(data))
}

function startAuditServer() {
  const now = new Date().toISOString()
  const state = {
    populated: false,
  }

  const server = http.createServer((req, res) => {
    const rawPath = (req.url || '/').split('?')[0]
    const p = rawPath.startsWith('/') ? rawPath : '/'

    if (p === '/api/v1/auth/setup') return json(res, 200, { initialized: true })
    if (p === '/api/v1/auth/me') {
      return json(res, 200, { username: 'admin', totp_enabled: false, session_expires_at: now })
    }
    if (p === '/api/v1/auth/sessions') {
      return json(res, 200, {
        items: state.populated
          ? [
              {
                id: 'ses_1',
                ip: '203.0.113.10',
                user_agent: 'Mozilla/5.0',
                current: true,
                created_at: now,
                expires_at: now,
                last_used_at: now,
              },
            ]
          : [],
      })
    }
    if (p === '/api/v1/overview') {
      return json(res, 200, {
        nodes: { total: 1, online: 1 },
        frps: { total: 1, running: 1, failed: 0 },
        frpc: { total: 1, running: 1, failed: 0 },
        tunnels: { total: 1, enabled: 1, running: 1, error: 0 },
        traffic_today: { bytes_in: 1024, bytes_out: 2048 },
        firing_alerts: state.populated ? 1 : 0,
        recent_events: [],
      })
    }
    if (p === '/api/v1/system/info') {
      return json(res, 200, {
        version: '0.1.0-test',
        commit: 'a11ytest',
        frp_baseline_version: '0.72.1',
        schema_version: 1,
        agent_protocol: { min: 1, max: 1 },
        started_at: now,
      })
    }
    if (p === '/api/v1/settings') {
      return json(res, 200, {
        public_url: '',
        timezone: 'Asia/Shanghai',
        frp_download_mirror: '',
        event_retention_days: 30,
        audit_retention_days: 90,
        hourly_stats_days: 30,
        daily_stats_days: 365,
      })
    }
    if (p === '/api/v1/nodes') {
      const items = state.populated
        ? [
            {
              id: 'nod_1',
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
              last_ip: '203.0.113.10',
              last_seen_at: now,
              created_at: now,
            },
          ]
        : []
      return json(res, 200, { items, page: 1, page_size: 20, total: items.length })
    }
    if (p.startsWith('/api/v1/nodes/') && p.endsWith('/orphans')) {
      return json(res, 200, { items: [] })
    }
    if (p === '/api/v1/frps') {
      const items = state.populated
        ? [
            {
              id: 'frps_1',
              node_id: 'nod_1',
              name: 'hk-frps',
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
                id: 'frps_1',
                node_id: 'nod_1',
                node_name: 'gw-hk-01',
                kind: 'frps',
                name: 'hk-frps',
                desired_state: 'running',
                state: 'running',
                version: '0.72.1',
                config_revision: 1,
                applied_revision: 1,
                last_error: '',
                created_at: now,
                updated_at: now,
              },
              sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
              created_at: now,
              updated_at: now,
            },
          ]
        : []
      return json(res, 200, { items })
    }
    if (p === '/api/v1/frpc') {
      const items = state.populated
        ? [
            {
              id: 'frpc_1',
              node_id: 'nod_1',
              frps_id: 'frps_1',
              name: 'edge-frpc',
              options: {},
              instance: {
                id: 'frpc_1',
                node_id: 'nod_1',
                node_name: 'gw-hk-01',
                kind: 'frpc',
                name: 'edge-frpc',
                desired_state: 'running',
                state: 'running',
                version: '0.72.1',
                config_revision: 1,
                applied_revision: 1,
                last_error: '',
                created_at: now,
                updated_at: now,
              },
              sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
              created_at: now,
              updated_at: now,
            },
          ]
        : []
      return json(res, 200, { items })
    }
    if (p === '/api/v1/tunnels') {
      const items = state.populated
        ? [
            {
              id: 'tun_1',
              frpc_id: 'frpc_1',
              node_id: 'nod_1',
              node_name: 'gw-hk-01',
              frps_id: 'frps_1',
              name: 'ssh-tunnel',
              type: 'tcp',
              enabled: true,
              local_ip: '127.0.0.1',
              local_port: 22,
              remote_port: 6022,
              custom_domains: [],
              subdomain: '',
              locations: [],
              secret_name: '',
              secrets_set: [],
              header_names: { request_headers: [], response_headers: [], plugin_request_headers: [] },
              remark: '',
              status: 'running',
              sync: { desired_revision: 1, applied_revision: 1, status: 'synced', last_error: '' },
              last_error: '',
              created_at: now,
              updated_at: now,
            },
          ]
        : []
      return json(res, 200, { items, page: 1, page_size: 20, total: items.length })
    }
    if (p === '/api/v1/alert-events') {
      const items = state.populated
        ? [
            {
              id: 'ale_1',
              rule_id: 'alr_1',
              rule_type: 'node_offline',
              status: 'firing',
              target_type: 'node',
              target_id: 'nod_1',
              target_name: 'gw-hk-01',
              message: '节点 gw-hk-01 心跳超时，请注意排查网络连接状况并确认主机存活。',
              deliveries: [
                {
                  channel_id: 'ch_1',
                  channel_name: 'Ops Webhook',
                  kind: 'firing',
                  status: 'sent',
                  last_error: '',
                  updated_at: now,
                },
              ],
              fired_at: now,
              resolved_at: null,
            },
          ]
        : []
      return json(res, 200, { items, page: 1, page_size: 20, total: items.length })
    }
    if (p === '/api/v1/alert-rules') {
      const items = state.populated
        ? [
            {
              id: 'alr_1',
              name: '节点离线告警',
              type: 'node_offline',
              enabled: true,
              threshold_seconds: 60,
              cooldown_seconds: 300,
              channel_ids: ['ch_1'],
              created_at: now,
              updated_at: now,
            },
          ]
        : []
      return json(res, 200, { items })
    }
    if (p === '/api/v1/alert-channels') {
      const items = state.populated
        ? [
            {
              id: 'ch_1',
              name: 'Ops Webhook',
              type: 'webhook',
              enabled: true,
              created_at: now,
              updated_at: now,
            },
          ]
        : []
      return json(res, 200, { items })
    }
    if (p === '/api/v1/node-events') {
      const items = state.populated
        ? [
            {
              id: 'nev_1',
              node_id: 'nod_1',
              node_name: 'gw-hk-01',
              level: 'info',
              type: 'node.connected',
              message: '节点已重连面板',
              occurred_at: now,
            },
          ]
        : []
      return json(res, 200, { items, page: 1, page_size: 20, total: items.length })
    }
    if (p === '/api/v1/audit-logs') {
      const items = state.populated
        ? [
            {
              id: 'aud_1',
              actor: 'admin',
              action: 'tunnel.create',
              resource_type: 'tunnel',
              resource_id: 'tun_1',
              request_id: 'req_aud_1',
              ip: '203.0.113.10',
              created_at: now,
            },
          ]
        : []
      return json(res, 200, { items, page: 1, page_size: 20, total: items.length })
    }
    if (p === '/api/v1/frp-releases') {
      const items = state.populated
        ? [
            {
              version: '0.72.1',
              tag_name: 'v0.72.1',
              published_at: now,
              recommended: true,
              supported: true,
              disable_reason: '',
              assets: [{ os: 'linux', arch: 'amd64', size_bytes: 12345678, sha256: 'abc' }],
            },
          ]
        : []
      return json(res, 200, { items, cache_status: 'ok', last_success_at: now, error_reason: null })
    }
    if (p === '/api/v1/backups') {
      const items = state.populated
        ? [
            {
              id: 'bak_1',
              filename: 'zfrp-backup.zbak',
              size_bytes: 4096,
              trigger: 'manual',
              created_at: now,
            },
          ]
        : []
      return json(res, 200, { items, page: 1, page_size: 20, total: items.length })
    }
    if (p === '/api/v1/stats/traffic') {
      const hour = new Date(Date.now() - 3600_000)
      hour.setUTCMinutes(0, 0, 0)
      return json(res, 200, {
        granularity: 'hour',
        total: { bytes_in: state.populated ? 1024 : 0, bytes_out: state.populated ? 2048 : 0 },
        points: state.populated
          ? [{ at: hour.toISOString(), bytes_in: 1024, bytes_out: 2048, max_conns: 3 }]
          : [],
      })
    }
    if (p === '/api/v1/traffic/top') {
      const items = state.populated
        ? [
            {
              id: 'tun_1',
              name: 'ssh-tunnel',
              bytes_in: 1024,
              bytes_out: 2048,
              total_bytes: 3072,
            },
          ]
        : []
      return json(res, 200, { items, dimension: 'tunnel' })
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
      resolve({ server, state, baseUrl: `http://127.0.0.1:${addr.port}` })
    })
  })
}

const { server, state, baseUrl } = await startAuditServer()
const browser = await chromium.launch({ headless: true })

const ROUTES = [
  '/',
  '/frps',
  '/devices',
  '/devices?tab=frpc',
  '/devices?tab=enrollments',
  '/devices?tab=orphans',
  '/tunnels',
  '/tunnels?tab=visitors',
  '/stats',
  '/logs',
  '/logs?tab=events',
  '/logs?tab=audit',
  '/alerts',
  '/alerts?tab=rules',
  '/alerts?tab=channels',
  '/releases',
  '/releases?tab=jobs',
  '/backups',
  '/backups?tab=schedule',
  '/backups?tab=restore',
  '/settings',
  '/settings?tab=security',
  '/settings?tab=sessions',
]
const VIEWPORTS = [
  { name: '1440', width: 1440, height: 900 },
  { name: '768', width: 768, height: 1024 },
  { name: '360', width: 360, height: 780 },
]

try {
  // 1) 真实 DOM 检查：768px 下空告警表不产生横向滚动且不设无意义的 tabindex="0"；有数据时可横向滚动且可键盘聚焦并滚动
  {
    const ctx = await browser.newContext({ viewport: { width: 768, height: 1024 } })
    const page = await ctx.newPage()

    state.populated = false
    await page.goto(`${baseUrl}/alerts`, { waitUntil: 'networkidle' })
    await page.getByText('暂无告警历史记录').waitFor({ state: 'visible', timeout: 8000 })
    const emptyMetrics = await page.evaluate(() => {
      const container = document.querySelector('.desktop-table-wrap .n-scrollbar-container')
      const wrap = document.querySelector('.desktop-table-wrap')
      return {
        hasContainer: Boolean(container),
        containerScrollWidth: container?.scrollWidth ?? 0,
        containerClientWidth: container?.clientWidth ?? 0,
        containerTabindex: container?.getAttribute('tabindex'),
        wrapTabindex: wrap?.getAttribute('tabindex'),
      }
    })
    assert.equal(emptyMetrics.hasContainer, true)
    assert.ok(
      emptyMetrics.containerScrollWidth <= emptyMetrics.containerClientWidth + 1,
      `empty alerts table at 768px must not overflow horizontally: ${JSON.stringify(emptyMetrics)}`,
    )
    assert.notEqual(emptyMetrics.containerTabindex, '0', 'non-scrollable empty table must not get tabindex=0')
    assert.notEqual(emptyMetrics.wrapTabindex, '0')
    console.log('✓ Empty /alerts at 768px has zero horizontal overflow and no focusable scroll trap')

    state.populated = true
    await page.reload({ waitUntil: 'networkidle' })
    await page.getByText('Ops Webhook').first().waitFor({ state: 'visible', timeout: 8000 })
    const popMetrics = await page.evaluate(() => {
      const container = document.querySelector('.desktop-table-wrap .n-scrollbar-container')
      return {
        scrollWidth: container?.scrollWidth ?? 0,
        clientWidth: container?.clientWidth ?? 0,
        tabindex: container?.getAttribute('tabindex'),
        role: container?.getAttribute('role'),
        ariaLabel: container?.getAttribute('aria-label'),
      }
    })
    assert.ok(popMetrics.scrollWidth > popMetrics.clientWidth + 1, `expected populated table overflow: ${JSON.stringify(popMetrics)}`)
    assert.equal(popMetrics.tabindex, '0')
    assert.equal(popMetrics.role, 'region')
    assert.ok(popMetrics.ariaLabel && popMetrics.ariaLabel.length > 0)

    await page.locator('.desktop-table-wrap .n-scrollbar-container').focus()
    await page.keyboard.press('ArrowRight')
    await page.waitForTimeout(80)
    const scrolled = await page.evaluate(
      () => document.querySelector('.desktop-table-wrap .n-scrollbar-container')?.scrollLeft ?? 0,
    )
    assert.ok(scrolled > 0, `ArrowRight on focused scroll container should scroll horizontally, got scrollLeft=${scrolled}`)
    await ctx.close()
    console.log('✓ Populated /alerts at 768px exposes focusable region with aria-label and keyboard horizontal scroll')
  }

  // 2) 全页面 × 1440/768/360 × (空表 + 有数据) axe-core 全面扫描
  const allFindings = new Map()
  for (const mode of [false, true]) {
    state.populated = mode
    const modeLabel = mode ? 'populated' : 'empty'
    for (const vp of VIEWPORTS) {
      const ctx = await browser.newContext({ viewport: { width: vp.width, height: vp.height } })
      const page = await ctx.newPage()

      for (const routePath of ROUTES) {
        await page.goto(`${baseUrl}${routePath}`, { waitUntil: 'networkidle' })
        // 核实公共头部位于 banner landmark 内
        const headerInBanner = await page.evaluate(() => {
          const title = document.querySelector('.header-page-title')
          return Boolean(title && title.closest('[role="banner"], header'))
        })
        assert.equal(headerInBanner, true, `${routePath} at ${vp.name} header-page-title must sit in a banner landmark`)

        const result = await new AxeBuilder({ page }).analyze()
        const unexpectedSeriousOrCritical = []
        const thirdPartyNCardHeading = []
        for (const v of result.violations) {
          if (v.impact === 'serious' || v.impact === 'critical') {
            if (v.id === 'aria-required-attr') {
              const nonNCard = v.nodes.filter(
                (n) => !/\.n-card-header(__main)?\[role="heading"\]/.test(n.target.join(' ')),
              )
              if (nonNCard.length > 0) {
                unexpectedSeriousOrCritical.push({ ...v, nodes: nonNCard })
              } else {
                thirdPartyNCardHeading.push({
                  mode: modeLabel,
                  vp: vp.name,
                  route: routePath,
                  count: v.nodes.length,
                })
              }
            } else {
              unexpectedSeriousOrCritical.push(v)
            }
          } else {
            const key = `${v.impact}:${v.id}`
            if (!allFindings.has(key)) {
              allFindings.set(key, {
                id: v.id,
                impact: v.impact,
                help: v.help,
                occurrences: [],
              })
            }
            allFindings.get(key).occurrences.push({
              mode: modeLabel,
              vp: vp.name,
              route: routePath,
              targets: v.nodes.map((n) => n.target.join(' ')).slice(0, 4),
            })
          }
        }
        assert.equal(
          unexpectedSeriousOrCritical.length,
          0,
          `${modeLabel} ${routePath} @ ${vp.name}px had unexpected serious/critical axe violations: ${JSON.stringify(unexpectedSeriousOrCritical, null, 2)}`,
        )
        if (thirdPartyNCardHeading.length > 0) {
          allFindings.set('thirdPartyNCardHeading:' + routePath, thirdPartyNCardHeading[0])
        }
      }
      await ctx.close()
    }
  }

  console.log('✓ Zero fixable serious/critical axe violations across all 23 route+tab views × 3 viewports × empty/populated!')
  console.log('AXE_MOD_MINOR_AND_N_CARD=' + JSON.stringify([...allFindings.values()], null, 2))
  console.log('ALL_A11Y_AUDIT_TESTS_PASSED')
} finally {
  await browser.close()
  server.close()
}
