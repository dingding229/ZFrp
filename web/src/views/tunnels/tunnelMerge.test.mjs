import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  applyMergeChoices,
  cloneMergeSnapshot,
  computeTunnelThreeWayMerge,
  formatHealthCheck,
  formatLocalTarget,
  snapshotFromTunnel,
} from './tunnelMerge.ts'

function makeTunnel(overrides = {}) {
  return {
    id: 'tun_1',
    frpc_id: 'frpc_1',
    frpc_name: 'home-frpc',
    node_id: 'node_1',
    node_name: 'home-node',
    frps_id: 'frps_1',
    frps_name: 'main-frps',
    name: 'ssh-tunnel',
    type: 'tcp',
    enabled: true,
    local_ip: '127.0.0.1',
    local_port: 22,
    remote_port: 6000,
    custom_domains: [],
    subdomain: null,
    lb_group: '',
    remark: '',
    options: {},
    secrets_set: [],
    header_names: {
      request_headers: [],
      response_headers: [],
      plugin_request_headers: [],
    },
    access_address: '1.2.3.4:6000',
    visitor_hint: null,
    status: 'online',
    sync: {
      latest_revision: 1,
      applied_revision: 1,
      status: 'synced',
      error: null,
      updated_at: '2026-01-01T00:00:00Z',
    },
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:01Z',
    ...overrides,
  }
}

describe('computeTunnelThreeWayMerge', () => {
  it('1. 甲只改备注、乙改为插件：不应编造“我的输入”或产生虚假插件冲突', () => {
    const origT = makeTunnel()
    const latestT = makeTunnel({
      updated_at: '2026-01-01T00:01:00Z',
      local_ip: '',
      local_port: null,
      options: {
        plugin: {
          type: 'unix_domain_socket',
          unix_path: '/var/run/app.sock',
        },
      },
    })

    const orig = snapshotFromTunnel(origT)
    const latest = snapshotFromTunnel(latestT)
    const mine = cloneMergeSnapshot(orig)
    mine.remark = '由甲修改的备注'

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 0)
    assert.equal(res.autoAdopted.length, 1)
    assert.equal(res.autoAdopted[0].key, 'localTarget')

    const applied = applyMergeChoices(res, {})
    assert.equal(applied.snapshot.remark, '由甲修改的备注')
    assert.deepEqual(applied.snapshot.localTarget, {
      mode: 'plugin',
      plugin: {
        type: 'unix_domain_socket',
        unix_path: '/var/run/app.sock',
      },
    })
  })

  it('2a. 甲改本地端口、乙启用插件：localTarget 作为整体冲突且不丢失 3333', () => {
    const orig = snapshotFromTunnel(makeTunnel({ local_ip: '127.0.0.1', local_port: 22 }))
    const latest = snapshotFromTunnel(
      makeTunnel({
        updated_at: '2026-01-01T00:01:00Z',
        local_ip: '',
        local_port: null,
        options: {
          plugin: {
            type: 'unix_domain_socket',
            unix_path: '/tmp/test.sock',
          },
        },
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.localTarget = { mode: 'direct', local_ip: '127.0.0.1', local_port: 3333 }

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 1)
    assert.equal(res.conflicts[0].key, 'localTarget')
    assert.match(res.conflicts[0].mineDisplay, /127\.0\.0\.1:3333/)
    assert.match(res.conflicts[0].latestDisplay, /unix_domain_socket/)
    assert.equal(res.conflicts[0].latestDisplay.includes('{'), false)

    const pickedMine = applyMergeChoices(res, { localTarget: 'mine' })
    assert.deepEqual(pickedMine.snapshot.localTarget, {
      mode: 'direct',
      local_ip: '127.0.0.1',
      local_port: 3333,
    })

    const pickedDefault = applyMergeChoices(res, {})
    assert.equal(pickedDefault.snapshot.localTarget.mode, 'plugin')
  })

  it('2b. 反向：甲改插件目录、乙停用插件改直连，不丢失甲对插件的修改', () => {
    const orig = snapshotFromTunnel(
      makeTunnel({
        local_ip: '',
        local_port: null,
        options: {
          plugin: {
            type: 'static_file',
            local_path: '/srv/a',
          },
        },
      }),
    )
    const latest = snapshotFromTunnel(
      makeTunnel({
        updated_at: '2026-01-01T00:01:00Z',
        local_ip: '127.0.0.1',
        local_port: 8080,
        options: {},
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.localTarget = {
      mode: 'plugin',
      plugin: { type: 'static_file', local_path: '/srv/b' },
    }

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 1)
    assert.equal(res.conflicts[0].key, 'localTarget')
    assert.match(res.conflicts[0].mineDisplay, /\/srv\/b/)
    assert.match(res.conflicts[0].latestDisplay, /127\.0\.0\.1:8080/)

    const pickedMine = applyMergeChoices(res, { localTarget: 'mine' })
    assert.deepEqual(pickedMine.snapshot.localTarget, {
      mode: 'plugin',
      plugin: { type: 'static_file', local_path: '/srv/b' },
    })
  })

  it('3. 双方改不同的 options 字段（加密 vs 带宽/健康检查）：无冲突自动合入', () => {
    const orig = snapshotFromTunnel(makeTunnel())
    const latest = snapshotFromTunnel(
      makeTunnel({
        updated_at: '2026-01-01T00:01:00Z',
        options: {
          bandwidth_limit: '2MB',
          bandwidth_limit_mode: 'client',
          health_check: { type: 'tcp', interval_seconds: 15, timeout_seconds: 3 },
        },
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.use_encryption = true

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 0)
    const keys = res.autoAdopted.map((x) => x.key).sort()
    assert.deepEqual(keys, ['bandwidth_limit', 'health_check'])

    const applied = applyMergeChoices(res, {})
    assert.equal(applied.snapshot.use_encryption, true)
    assert.equal(applied.snapshot.bandwidth_limit, '2MB (client)')
    assert.deepEqual(applied.snapshot.health_check, {
      type: 'tcp',
      interval_seconds: 15,
      timeout_seconds: 3,
    })
    assert.match(formatHealthCheck(applied.snapshot.health_check), /TCP 端口探测/)
    assert.equal(formatHealthCheck(applied.snapshot.health_check).includes('{'), false)
  })

  it('4. 双方改同一字段（远程端口）且对方另改停用状态：默认采用最新，可选保留我的输入', () => {
    const orig = snapshotFromTunnel(makeTunnel({ remote_port: 6000, enabled: true }))
    const latest = snapshotFromTunnel(
      makeTunnel({ updated_at: '2026-01-01T00:01:00Z', remote_port: 6005, enabled: false }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.remark = '甲只改了备注和端口'
    mine.remote_port = 6001

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.autoAdopted.length, 1)
    assert.equal(res.autoAdopted[0].key, 'enabled')
    assert.equal(res.conflicts.length, 1)
    assert.equal(res.conflicts[0].key, 'remote_port')
    assert.equal(res.conflicts[0].defaultChoice, 'latest')

    const keepDefault = applyMergeChoices(res, {})
    assert.equal(keepDefault.snapshot.enabled, false)
    assert.equal(keepDefault.snapshot.remote_port, 6005)
    assert.equal(keepDefault.snapshot.remark, '甲只改了备注和端口')

    const keepMinePort = applyMergeChoices(res, { remote_port: 'mine' })
    assert.equal(keepMinePort.snapshot.enabled, false)
    assert.equal(keepMinePort.snapshot.remote_port, 6001)
  })

  it('5. 乙换了负载均衡组（整体比较）且未改组名的一方无冲突采用新组', () => {
    const orig = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        remote_port: null,
        custom_domains: ['app.example.com'],
        lb_group: 'group-a',
      }),
    )
    const latest = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        updated_at: '2026-01-01T00:01:00Z',
        remote_port: null,
        custom_domains: ['app.example.com'],
        lb_group: 'group-b',
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.remark = 'web node'

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 0)
    assert.equal(res.autoAdopted.length, 1)
    assert.equal(res.autoAdopted[0].key, 'lb_group')
    const applied = applyMergeChoices(res, {})
    assert.equal(applied.snapshot.lb_group, 'group-b')
    assert.equal(applied.snapshot.remark, 'web node')
  })

  it('6. 再次冲突（连续两次 stale_object）：基于上轮合并基准继续正确合并', () => {
    const v1 = makeTunnel({ remote_port: 6000, enabled: true })
    const v2 = makeTunnel({
      updated_at: '2026-01-01T00:01:00Z',
      remote_port: 6005,
      enabled: false,
    })

    const orig1 = snapshotFromTunnel(v1)
    const latest1 = snapshotFromTunnel(v2)
    const mine1 = cloneMergeSnapshot(orig1)
    mine1.remark = '甲的备注'
    mine1.remote_port = 6001

    const res1 = computeTunnelThreeWayMerge(orig1, latest1, mine1)
    // 甲选择保留自己的端口 6001，同时接受了乙的 enabled=false
    const merged1 = applyMergeChoices(res1, { remote_port: 'mine' }).snapshot
    assert.equal(merged1.enabled, false)
    assert.equal(merged1.remote_port, 6001)

    // 甲点保存前，丙又提交了 v3（开启压缩并把端口改为 6009，新增请求头 X-C）
    const v3 = makeTunnel({
      type: 'http',
      updated_at: '2026-01-01T00:02:00Z',
      remote_port: 6009,
      enabled: false,
      options: { use_compression: true },
      header_names: {
        request_headers: ['X-C'],
        response_headers: [],
        plugin_request_headers: [],
      },
    })
    const orig2 = snapshotFromTunnel(v2)
    const latest2 = snapshotFromTunnel({ ...v3, type: 'tcp' })
    const res2 = computeTunnelThreeWayMerge(orig2, latest2, merged1)

    assert.equal(res2.conflicts.length, 1)
    assert.equal(res2.conflicts[0].key, 'remote_port')
    const adoptedKeys = res2.autoAdopted.map((x) => x.key)
    assert.ok(adoptedKeys.includes('use_compression'))
    assert.ok(adoptedKeys.includes('hdr:request_headers:X-C'))

    const final2 = applyMergeChoices(res2, { remote_port: 'latest' }).snapshot
    assert.equal(final2.remote_port, 6009)
    assert.equal(final2.use_compression, true)
    assert.equal(final2.enabled, false)
    assert.equal(final2.remark, '甲的备注')
    assert.equal(final2.headerStates.request_headers.existing['X-C']?.action, 'keep')
  })

  it('7. 不可读口令与请求头提示、输入不变性校验与可读格式化', () => {
    const orig = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        remote_port: null,
        custom_domains: ['a.example.com'],
        options: { http_user: 'admin' },
        secrets_set: ['http_password'],
        header_names: {
          request_headers: ['X-Trace'],
          response_headers: [],
          plugin_request_headers: [],
        },
      }),
    )
    const latest = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        updated_at: '2026-01-01T00:01:00Z',
        remote_port: null,
        custom_domains: ['a.example.com'],
        options: { http_user: 'admin' },
        secrets_set: ['http_password'],
        header_names: {
          request_headers: ['X-Trace', 'X-New'],
          response_headers: [],
          plugin_request_headers: [],
        },
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.secretInputs.http_password_entered = true
    mine.headerStates.request_headers.existing['X-Trace'].action = 'override'
    mine.headerStates.request_headers.added.push({ key: 'X-New', value: 'v1', allowEmpty: false })

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    // 验证快照不可变：修改 mine 不影响 res.mine
    mine.remark = 'mutated-after'
    assert.equal(res.mine.remark, '')

    // 验证口令与已有请求头均有“对方可能也修改过”明确警告
    assert.equal(res.hasUnreadableNotice, true)
    assert.ok(res.warnings.some((w) => w.includes('HTTP 认证密码')))
    assert.ok(res.warnings.some((w) => w.includes('X-Trace')))
    // 同名新增头冲突
    assert.equal(res.conflicts.length, 1)
    assert.equal(res.conflicts[0].kind, 'header_added')

    const localStr = formatLocalTarget({
      mode: 'plugin',
      plugin: { type: 'https2http', local_addr: '127.0.0.1:8080' },
    })
    assert.match(localStr, /https2http/)
    assert.match(localStr, /127\.0\.0\.1:8080/)
    assert.equal(localStr.includes('{'), false)
  })
})
