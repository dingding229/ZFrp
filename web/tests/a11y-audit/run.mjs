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

function makeInstance(id, kind, name, syncStatus = 'synced', syncError = '') {
  const now = new Date().toISOString()
  return {
    id,
    node_id: 'nod_1',
    node_name: 'gw-hk-01',
    kind,
    name,
    desired_state: 'running',
    state: syncStatus === 'failed' ? 'error' : 'running',
    desired_version: '0.72.1',
    version: '0.72.1',
    sync: {
      desired_revision: 1,
      applied_revision: syncStatus === 'failed' ? 0 : 1,
      status: syncStatus,
      error: syncError,
    },
    last_error: syncError,
    status_at: now,
  }
}

function makeTunnels(now, count) {
  const items = []
  for (let i = 1; i <= count; i++) {
    items.push({
      id: `tun_${i}`,
      frpc_id: 'frpc_1',
      node_id: 'nod_1',
      node_name: 'gw-hk-01',
      frps_id: 'frps_1',
      frps_name: 'hk-frps',
      name: `ssh-tunnel-${i}`,
      type: 'tcp',
      enabled: true,
      local_ip: '127.0.0.1',
      local_port: 2200 + i,
      remote_port: 6000 + i,
      custom_domains: [],
      subdomain: '',
      locations: [],
      secret_name: '',
      secrets_set: [],
      header_names: { request_headers: [], response_headers: [], plugin_request_headers: [] },
      remark: '',
      status: i === 2 ? 'error' : 'running',
      sync: {
        desired_revision: 1,
        applied_revision: i === 2 ? 0 : 1,
        status: i === 2 ? 'failed' : 'synced',
        error: i === 2 ? '端口 6002 已被占用，请在远程端口或配置中调整' : '',
      },
      last_error: '',
      created_at: now,
      updated_at: now,
    })
  }
  return items
}

function startAuditServer() {
  const now = new Date().toISOString()
  const state = {
    populated: false,
    setupNeeded: false,
    authenticated: true,
    loginMode: 'totp', // 'totp' | 'fail'
  }

  const server = http.createServer((req, res) => {
    const rawPath = (req.url || '/').split('?')[0]
    const p = rawPath.startsWith('/') ? rawPath : '/'

    if (p === '/api/v1/auth/setup') {
      return json(res, 200, { initialized: !state.setupNeeded })
    }
    if (p === '/api/v1/auth/login' && req.method === 'POST') {
      if (state.loginMode === 'totp') {
        return json(res, 401, {
          error: { code: 'totp_required', message: '请输入两步验证码', request_id: 'req_totp' },
        })
      }
      return json(res, 401, {
        error: { code: 'invalid_credentials', message: '用户名或密码错误', request_id: 'req_auth' },
      })
    }
    if (p === '/api/v1/auth/me') {
      if (!state.authenticated) {
        return json(res, 401, {
          error: { code: 'unauthorized', message: '未登录', request_id: 'req_me' },
        })
      }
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
        nodes: { total: state.populated ? 1 : 0, online: state.populated ? 1 : 0 },
        frps: { total: state.populated ? 1 : 0, running: state.populated ? 1 : 0, failed: 0 },
        frpc: { total: state.populated ? 1 : 0, running: state.populated ? 1 : 0, failed: 0 },
        tunnels: {
          total: state.populated ? 12 : 0,
          enabled: state.populated ? 12 : 0,
          running: state.populated ? 11 : 0,
          error: state.populated ? 1 : 0,
        },
        traffic_today: { bytes_in: state.populated ? 1024 : 0, bytes_out: state.populated ? 2048 : 0 },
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
              instance: makeInstance('frps_1', 'frps', 'hk-frps'),
              frpc_count: 1,
              tunnel_count: 12,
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
              instance: makeInstance('frpc_1', 'frpc', 'edge-frpc'),
              tunnel_count: 12,
              visitor_count: 1,
              created_at: now,
              updated_at: now,
            },
          ]
        : []
      return json(res, 200, { items })
    }
    if (p === '/api/v1/tunnels') {
      const items = state.populated ? makeTunnels(now, 10) : []
      return json(res, 200, {
        items,
        page: 1,
        page_size: 10,
        total: state.populated ? 35 : 0,
      })
    }
    if (p === '/api/v1/visitors') {
      const items = state.populated
        ? [
            {
              id: 'vis_1',
              frpc_id: 'frpc_1',
              node_id: 'nod_1',
              node_name: 'gw-hk-01',
              name: 'db-visitor',
              type: 'stcp',
              enabled: true,
              server_name: 'db-tunnel',
              bind_addr: '127.0.0.1',
              bind_port: 5432,
              secret_key_set: true,
              status: 'running',
              sync: { desired_revision: 1, applied_revision: 1, status: 'synced', error: '' },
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
      return json(res, 200, {
        items,
        page: 1,
        page_size: 20,
        total: state.populated ? 25 : 0,
      })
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
    if (p === '/api/v1/upgrades') {
      const items = state.populated
        ? [
            {
              id: 'upg_1',
              target_version: '0.72.1',
              status: 'running',
              items: [
                {
                  instance_id: 'frps_1',
                  instance_name: 'hk-frps',
                  node_name: 'gw-hk-01',
                  from_version: '0.71.0',
                  status: 'downloading',
                  error_code: '',
                  error_message: '',
                },
                {
                  instance_id: 'frpc_1',
                  instance_name: 'edge-frpc',
                  node_name: 'gw-hk-01',
                  from_version: '0.71.0',
                  status: 'rolled_back',
                  error_code: 'health_check_failed',
                  error_message: '新版本启动失败，已回退',
                },
              ],
              created_at: now,
              finished_at: null,
            },
          ]
        : []
      return json(res, 200, {
        items,
        page: 1,
        page_size: 10,
        total: state.populated ? 15 : 0,
      })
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
              name: 'ssh-tunnel-1',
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

async function runAxeAndAssert(page, label, findings) {
  const result = await new AxeBuilder({ page }).analyze()
  const unexpectedSeriousOrCritical = []
  const thirdPartyNCardHeading = []
  for (const v of result.violations) {
    if (v.impact === 'serious' || v.impact === 'critical') {
      if (v.id === 'aria-required-attr') {
        const nonNCard = v.nodes.filter(
          (n) =>
            !(
              /\.n-card-header(__main)?(\[role="heading"\])?/.test(n.target.join(' ')) &&
              /class="[^"]*\bn-card-header(__main)?\b/.test(n.html) &&
              /role="heading"/.test(n.html)
            ),
        )
        if (nonNCard.length > 0) {
          unexpectedSeriousOrCritical.push({ ...v, nodes: nonNCard })
        } else {
          thirdPartyNCardHeading.push({ label, count: v.nodes.length })
        }
      } else if (v.id === 'button-name') {
        // Naive UI NInputNumber 内置 +/- 步进按钮无可配 aria-label 属性
        const nonInputNumberBtn = v.nodes.filter(
          (n) => !/\.n-input__suffix\s*>\s*\.n-button/.test(n.target.join(' ')),
        )
        if (nonInputNumberBtn.length > 0) {
          unexpectedSeriousOrCritical.push({ ...v, nodes: nonInputNumberBtn })
        }
      } else if (v.id === 'label') {
        // Naive UI filterable NSelect 内置过滤 input（class="n-base-selection-input"）无外部 label 关联入口
        const nonSelectFilterInput = v.nodes.filter(
          (n) => !(/input\[placeholder=""\]/.test(n.target.join(' ')) && /n-base-selection-input/.test(n.html)),
        )
        if (nonSelectFilterInput.length > 0) {
          unexpectedSeriousOrCritical.push({ ...v, nodes: nonSelectFilterInput })
        }
      } else {
        unexpectedSeriousOrCritical.push(v)
      }
    } else if (findings) {
      const key = `${v.impact}:${v.id}`
      if (!findings.has(key)) {
        findings.set(key, {
          id: v.id,
          impact: v.impact,
          help: v.help,
          occurrences: [],
        })
      }
      findings.get(key).occurrences.push({
        label,
        targets: v.nodes.map((n) => n.target.join(' ')).slice(0, 4),
      })
    }
  }
  assert.equal(
    unexpectedSeriousOrCritical.length,
    0,
    `${label} had unexpected serious/critical axe violations: ${JSON.stringify(unexpectedSeriousOrCritical, null, 2)}`,
  )
  if (findings && thirdPartyNCardHeading.length > 0) {
    findings.set('thirdPartyNCardHeading:' + label, thirdPartyNCardHeading[0])
  }
}

async function createThemedContext(browser, viewport, theme) {
  const ctx = await browser.newContext({ viewport })
  await ctx.addInitScript((t) => {
    try {
      localStorage.setItem('zfrp:theme', t)
    } catch {
      // ignore
    }
  }, theme)
  return ctx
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
const THEMES = ['light', 'dark']

try {
  // 1) 空闲 3 秒零自触发回归测试（/tunnels 空表 + 有数据，1440px + 768px）
  for (const mode of [false, true]) {
    state.populated = mode
    for (const vp of [
      { name: '1440', width: 1440, height: 900 },
      { name: '768', width: 768, height: 1024 },
    ]) {
      const ctx = await browser.newContext({ viewport: { width: vp.width, height: vp.height } })
      await ctx.addInitScript(() => {
        const stats = { roCallbacks: 0, moCallbacks: 0, attrWrites: 0, rafCalls: 0 }
        window.__idleStats = stats

        const OrigRO = window.ResizeObserver
        window.ResizeObserver = class extends OrigRO {
          constructor(cb) {
            super((entries, obs) => {
              stats.roCallbacks += 1
              return cb(entries, obs)
            })
          }
        }

        const OrigMO = window.MutationObserver
        window.MutationObserver = class extends OrigMO {
          constructor(cb) {
            super((records, obs) => {
              stats.moCallbacks += 1
              return cb(records, obs)
            })
          }
        }

        const origSetAttr = Element.prototype.setAttribute
        Element.prototype.setAttribute = function (name, value) {
          if (this.closest && this.closest('.responsive-table')) {
            stats.attrWrites += 1
          }
          return origSetAttr.call(this, name, value)
        }
        const origRemoveAttr = Element.prototype.removeAttribute
        Element.prototype.removeAttribute = function (name) {
          if (this.closest && this.closest('.responsive-table')) {
            stats.attrWrites += 1
          }
          return origRemoveAttr.call(this, name)
        }

        const origRaf = window.requestAnimationFrame.bind(window)
        window.requestAnimationFrame = function (cb) {
          stats.rafCalls += 1
          return origRaf(cb)
        }
      })

      const page = await ctx.newPage()
      await page.goto(`${baseUrl}/tunnels`, { waitUntil: 'networkidle' })
      if (mode) {
        await page.getByText('ssh-tunnel-1', { exact: true }).waitFor({ state: 'visible', timeout: 8000 })
      } else {
        await page.getByText('暂无隧道', { exact: true }).waitFor({ state: 'visible', timeout: 8000 })
      }
      await page.waitForTimeout(500)
      const baseline = await page.evaluate(() => ({ ...window.__idleStats }))
      await page.waitForTimeout(3200)
      const after = await page.evaluate(() => ({ ...window.__idleStats }))

      const delta = {
        ro: after.roCallbacks - baseline.roCallbacks,
        mo: after.moCallbacks - baseline.moCallbacks,
        attr: after.attrWrites - baseline.attrWrites,
        raf: after.rafCalls - baseline.rafCalls,
      }
      assert.equal(delta.ro, 0, `/tunnels (${mode ? 'populated' : 'empty'} @ ${vp.name}px) ResizeObserver delta during 3.2s idle must be 0, got ${JSON.stringify(delta)}`)
      assert.equal(delta.mo, 0, `/tunnels (${mode ? 'populated' : 'empty'} @ ${vp.name}px) MutationObserver delta during 3.2s idle must be 0, got ${JSON.stringify(delta)}`)
      assert.equal(delta.attr, 0, `/tunnels (${mode ? 'populated' : 'empty'} @ ${vp.name}px) .responsive-table attribute writes during 3.2s idle must be 0, got ${JSON.stringify(delta)}`)
      assert.equal(delta.raf, 0, `/tunnels (${mode ? 'populated' : 'empty'} @ ${vp.name}px) rAF delta during 3.2s idle must be 0, got ${JSON.stringify(delta)}`)

      if (mode && vp.name === '1440') {
        const collapseBtn = page.locator('.n-layout-toggle-button').first()
        if ((await collapseBtn.count()) > 0) {
          await collapseBtn.click()
          await page.waitForTimeout(200)
          const attrsAfterCollapse = await page.evaluate(() => {
            const el = document.querySelector('.desktop-table-wrap [role="region"][tabindex="0"]')
            return el ? { tabindex: el.getAttribute('tabindex'), role: el.getAttribute('role') } : null
          })
          assert.deepEqual(attrsAfterCollapse, { tabindex: '0', role: 'region' })
        }
      }
      await ctx.close()
    }
  }
  console.log('✓ 3.2s idle regression test passed on empty & populated /tunnels at 1440px and 768px (ro/mo/attr/raf delta === 0)')

  // 2) 真实 DOM 检查：768px 下空告警表不滚动、无聚焦陷阱；有数据时可聚焦并横向滚动；选择多选框和分页无未命名控件
  {
    const ctx = await createThemedContext(browser, { width: 768, height: 1024 }, 'light')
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

    state.populated = true
    await page.reload({ waitUntil: 'networkidle' })
    await page.getByText('Ops Webhook').first().waitFor({ state: 'visible', timeout: 8000 })
    const popMetrics = await page.evaluate(() => {
      const container = document.querySelector('.desktop-table-wrap [tabindex="0"][role="region"]')
      return {
        found: Boolean(container),
        scrollWidth: container?.scrollWidth ?? 0,
        clientWidth: container?.clientWidth ?? 0,
        tabindex: container?.getAttribute('tabindex'),
        role: container?.getAttribute('role'),
        ariaLabel: container?.getAttribute('aria-label'),
      }
    })
    assert.equal(popMetrics.found, true)
    assert.ok(popMetrics.scrollWidth > popMetrics.clientWidth + 1, `expected populated table overflow: ${JSON.stringify(popMetrics)}`)
    assert.equal(popMetrics.tabindex, '0')
    assert.equal(popMetrics.role, 'region')
    assert.ok(popMetrics.ariaLabel && popMetrics.ariaLabel.length > 0)

    await page.locator('.desktop-table-wrap [tabindex="0"][role="region"]').focus()
    await page.keyboard.press('ArrowRight')
    await page.waitForTimeout(80)
    const scrolled = await page.evaluate(
      () => document.querySelector('.desktop-table-wrap [tabindex="0"][role="region"]')?.scrollLeft ?? 0,
    )
    assert.ok(scrolled > 0, `ArrowRight on focused scroll container should scroll horizontally, got scrollLeft=${scrolled}`)

    await page.goto(`${baseUrl}/tunnels`, { waitUntil: 'networkidle' })
    await page.getByText('ssh-tunnel-1', { exact: true }).waitFor({ state: 'visible', timeout: 8000 })
    const selectionCheck = await page.evaluate(() => {
      const checkboxes = [...document.querySelectorAll('.n-data-table .n-checkbox[role="checkbox"]')]
      const missingLabel = checkboxes.filter((el) => {
        const al = el.getAttribute('aria-label')
        return !al || al.trim().length === 0
      })
      const unlabelledInputs = [...document.querySelectorAll('.responsive-table-pagination input')].filter(
        (el) => !el.getAttribute('aria-label') && !el.getAttribute('aria-labelledby'),
      )
      return { totalCheckboxes: checkboxes.length, missingLabel: missingLabel.length, unlabelledInputs: unlabelledInputs.length }
    })
    assert.ok(selectionCheck.totalCheckboxes >= 2, `expected selection checkboxes on /tunnels: ${JSON.stringify(selectionCheck)}`)
    assert.equal(selectionCheck.missingLabel, 0)
    assert.equal(selectionCheck.unlabelledInputs, 0)
    await ctx.close()
    console.log('✓ Empty/populated /alerts scroll & keyboard check + /tunnels native checkbox & pagination check passed')
  }

  const allFindings = new Map()

  // 3) 认证页面（/setup + /login 密码页 + TOTP 步 + 错误提示），双主题 × 三视口
  for (const theme of THEMES) {
    for (const vp of VIEWPORTS) {
      const ctx = await createThemedContext(browser, { width: vp.width, height: vp.height }, theme)
      const page = await ctx.newPage()

      state.setupNeeded = true
      state.authenticated = false
      await page.goto(`${baseUrl}/setup`, { waitUntil: 'networkidle' })
      await page.getByRole('heading', { name: '初始化管理员' }).waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:/setup@${vp.name}`, allFindings)

      state.setupNeeded = false
      state.loginMode = 'totp'
      await page.goto(`${baseUrl}/login`, { waitUntil: 'networkidle' })
      await page.getByRole('heading', { name: '登录 ZFrp' }).waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:/login@${vp.name}`, allFindings)

      await page.getByLabel('用户名').fill('admin')
      await page.getByLabel('密码').fill('secret123456')
      await page.getByRole('button', { name: '登录', exact: true }).click()
      await page.getByRole('heading', { name: '两步验证' }).waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:/login-totp@${vp.name}`, allFindings)

      await ctx.close()
    }
  }
  state.setupNeeded = false
  state.authenticated = true
  console.log('✓ /setup and /login (credentials + TOTP) passed axe checks in light & dark themes across all 3 viewports')

  // 4) 全页面 × 1440/768/360 × (空表 + 有数据) × (浅色 + 深色) axe-core 全面扫描
  for (const theme of THEMES) {
    for (const mode of [false, true]) {
      state.populated = mode
      const modeLabel = mode ? 'populated' : 'empty'
      for (const vp of VIEWPORTS) {
        const ctx = await createThemedContext(browser, { width: vp.width, height: vp.height }, theme)
        const page = await ctx.newPage()

        for (const routePath of ROUTES) {
          await page.goto(`${baseUrl}${routePath}`, { waitUntil: 'networkidle' })
          const headerInBanner = await page.evaluate(() => {
            const title = document.querySelector('.header-page-title')
            return Boolean(title && title.closest('[role="banner"], header'))
          })
          assert.equal(headerInBanner, true, `${theme} ${routePath} at ${vp.name} header-page-title must sit in a banner landmark`)

          await runAxeAndAssert(page, `${theme}:${modeLabel}:${routePath}@${vp.name}`, allFindings)
        }
        await ctx.close()
      }
    }
  }
  console.log('✓ Zero fixable serious/critical axe violations across 23 routes × 3 viewports × empty/populated × light/dark!')

  // 5) 关键弹窗/抽屉真实交互态扫描（1440px 与 360px，浅色与深色）
  state.populated = true
  for (const theme of THEMES) {
    for (const vp of [
      { name: '1440', width: 1440, height: 900 },
      { name: '360', width: 360, height: 780 },
    ]) {
      const ctx = await createThemedContext(browser, { width: vp.width, height: vp.height }, theme)
      const page = await ctx.newPage()

      // Frps 详情抽屉 & 导入配置抽屉
      await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
      await page.getByText('hk-frps', { exact: true }).first().click()
      await page.locator('.n-drawer').first().waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:frps-detail-drawer@${vp.name}`, allFindings)

      await page.goto(`${baseUrl}/frps`, { waitUntil: 'networkidle' })
      await page.getByRole('button', { name: /导入现有配置/ }).first().click()
      await page.locator('.n-drawer').first().waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:frps-import-drawer@${vp.name}`, allFindings)

      // Tunnels 新建隧道弹窗
      await page.goto(`${baseUrl}/tunnels`, { waitUntil: 'networkidle' })
      await page.getByRole('button', { name: /新建隧道/ }).first().click()
      await page.locator('.n-modal, [role="dialog"]').first().waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:tunnels-form-modal@${vp.name}`, allFindings)

      // Devices 创建注册码弹窗 & 设备详情抽屉
      await page.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
      await page.getByRole('button', { name: /创建注册码/ }).first().click()
      await page.locator('.n-modal, [role="dialog"]').first().waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:devices-enroll-modal@${vp.name}`, allFindings)

      await page.goto(`${baseUrl}/devices`, { waitUntil: 'networkidle' })
      await page.getByText('gw-hk-01', { exact: true }).first().click()
      await page.locator('.n-drawer').first().waitFor({ state: 'visible', timeout: 8000 })
      await runAxeAndAssert(page, `${theme}:devices-detail-drawer@${vp.name}`, allFindings)

      await ctx.close()
    }
  }
  console.log('✓ Interactive drawers & modals passed axe checks in light & dark themes')

  console.log('AXE_MOD_MINOR_AND_N_CARD=' + JSON.stringify([...allFindings.values()], null, 2))
  console.log('ALL_A11Y_AUDIT_TESTS_PASSED')
} finally {
  await browser.close()
  server.close()
}
