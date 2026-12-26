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
    mine.localTarget = { mode: 'direct', local_ip: '127.0.0.1', local_port: 3333, health_check: null }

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
      health_check: null,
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
    assert.deepEqual(keys, ['bandwidth_limit', 'localTarget'])

    const applied = applyMergeChoices(res, {})
    assert.equal(applied.snapshot.use_encryption, true)
    assert.equal(applied.snapshot.bandwidth_limit, '2MB (client)')
    assert.equal(applied.snapshot.localTarget.mode, 'direct')
    assert.deepEqual(applied.snapshot.localTarget.health_check, {
      type: 'tcp',
      interval_seconds: 15,
      timeout_seconds: 3,
    })
    assert.match(formatHealthCheck(applied.snapshot.localTarget.health_check), /TCP 端口探测/)
    assert.equal(formatHealthCheck(applied.snapshot.localTarget.health_check).includes('{'), false)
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
    const merged1 = applyMergeChoices(res1, { remote_port: 'mine' }).snapshot
    assert.equal(merged1.enabled, false)
    assert.equal(merged1.remote_port, 6001)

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

  it('7. 原隧道有健康检查，甲改用插件、乙改本地端口：默认采用最新值时保留健康检查，且支持再次冲突', () => {
    const v1 = makeTunnel({
      local_ip: '127.0.0.1',
      local_port: 22,
      options: {
        health_check: { type: 'tcp', timeout_seconds: 3, interval_seconds: 10 },
      },
    })
    const v2 = makeTunnel({
      updated_at: '2026-01-01T00:01:00Z',
      local_ip: '127.0.0.1',
      local_port: 23,
      options: {
        health_check: { type: 'tcp', timeout_seconds: 3, interval_seconds: 10 },
      },
    })

    const orig1 = snapshotFromTunnel(v1)
    const latest1 = snapshotFromTunnel(v2)
    const mine1 = cloneMergeSnapshot(orig1)
    mine1.localTarget = {
      mode: 'plugin',
      plugin: { type: 'unix_domain_socket', unix_path: '/var/run/ssh.sock' },
    }

    const res1 = computeTunnelThreeWayMerge(orig1, latest1, mine1)
    assert.equal(res1.conflicts.length, 1)
    assert.equal(res1.conflicts[0].key, 'localTarget')
    assert.match(res1.conflicts[0].latestDisplay, /127\.0\.0\.1:23/)
    assert.match(res1.conflicts[0].latestDisplay, /TCP 端口探测/)
    assert.match(res1.conflicts[0].mineDisplay, /unix_domain_socket/)

    // 默认“采用最新值”：必须完整保留 23 与原健康检查，绝不无提示丢失
    const adoptedLatest = applyMergeChoices(res1, {})
    assert.deepEqual(adoptedLatest.snapshot.localTarget, {
      mode: 'direct',
      local_ip: '127.0.0.1',
      local_port: 23,
      health_check: { type: 'tcp', timeout_seconds: 3, interval_seconds: 10 },
    })

    // 若第一轮甲选择了“保留我的插件”，随后再次遇到 stale_object（丙改为 24 + 健康检查并改备注）
    const keptPlugin = applyMergeChoices(res1, { localTarget: 'mine' }).snapshot
    assert.equal(keptPlugin.localTarget.mode, 'plugin')

    const v3 = makeTunnel({
      updated_at: '2026-01-01T00:02:00Z',
      local_ip: '127.0.0.1',
      local_port: 24,
      remark: '丙改备注',
      options: {
        health_check: { type: 'tcp', timeout_seconds: 5, interval_seconds: 10 },
      },
    })
    const res2 = computeTunnelThreeWayMerge(snapshotFromTunnel(v2), snapshotFromTunnel(v3), keptPlugin)
    assert.equal(res2.conflicts.length, 1)
    assert.equal(res2.conflicts[0].key, 'localTarget')
    assert.match(res2.conflicts[0].latestDisplay, /127\.0\.0\.1:24/)
    assert.match(res2.conflicts[0].latestDisplay, /超时=5s/)

    // 第二轮再按默认选最新值时，仍能完整恢复 v3 的 24 与健康检查
    const round2Adopted = applyMergeChoices(res2, {})
    assert.equal(round2Adopted.snapshot.remark, '丙改备注')
    assert.deepEqual(round2Adopted.snapshot.localTarget, {
      mode: 'direct',
      local_ip: '127.0.0.1',
      local_port: 24,
      health_check: { type: 'tcp', timeout_seconds: 5, interval_seconds: 10 },
    })
  })

  it('8. 反向场景：原隧道有健康检查，甲改本地端口、乙改为插件：选哪一边就完整采用哪一边', () => {
    const orig = snapshotFromTunnel(
      makeTunnel({
        local_ip: '127.0.0.1',
        local_port: 22,
        options: { health_check: { type: 'tcp', interval_seconds: 10 } },
      }),
    )
    const latest = snapshotFromTunnel(
      makeTunnel({
        updated_at: '2026-01-01T00:01:00Z',
        local_ip: '',
        local_port: null,
        options: { plugin: { type: 'unix_domain_socket', unix_path: '/tmp/app.sock' } },
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.localTarget = {
      mode: 'direct',
      local_ip: '127.0.0.1',
      local_port: 23,
      health_check: { type: 'tcp', interval_seconds: 10 },
    }

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 1)
    assert.equal(res.conflicts[0].key, 'localTarget')
    assert.match(res.conflicts[0].latestDisplay, /不支持健康检查/)
    assert.match(res.conflicts[0].mineDisplay, /127\.0\.0\.1:23/)
    assert.match(res.conflicts[0].mineDisplay, /TCP 端口探测/)

    const chooseLatest = applyMergeChoices(res, { localTarget: 'latest' })
    assert.deepEqual(chooseLatest.snapshot.localTarget, {
      mode: 'plugin',
      plugin: { type: 'unix_domain_socket', unix_path: '/tmp/app.sock' },
    })

    const chooseMine = applyMergeChoices(res, { localTarget: 'mine' })
    assert.deepEqual(chooseMine.snapshot.localTarget, {
      mode: 'direct',
      local_ip: '127.0.0.1',
      local_port: 23,
      health_check: { type: 'tcp', interval_seconds: 10 },
    })
  })

  it('9. 只有一方改健康检查（合并在 localTarget 整体中）：自动采用修改且不影响另改的字段', () => {
    const orig = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        remote_port: null,
        custom_domains: ['app.example.com'],
      }),
    )
    const latest = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        updated_at: '2026-01-01T00:01:00Z',
        remote_port: null,
        custom_domains: ['app.example.com'],
        options: {
          health_check: { type: 'http', path: '/healthz', interval_seconds: 10 },
        },
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.remark = '只改了备注'

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 0)
    assert.equal(res.autoAdopted.length, 1)
    assert.equal(res.autoAdopted[0].key, 'localTarget')
    assert.match(res.autoAdopted[0].to, /HTTP 状态探测.*\/healthz/)

    const applied = applyMergeChoices(res, {})
    assert.equal(applied.snapshot.remark, '只改了备注')
    assert.equal(applied.snapshot.localTarget.mode, 'direct')
    assert.deepEqual(applied.snapshot.localTarget.health_check, {
      type: 'http',
      path: '/healthz',
      interval_seconds: 10,
    })
  })

  it('10. 双方改成相同的本地目标与健康检查：不报冲突、不标为自动采用并完整保留一致结果', () => {
    const orig = snapshotFromTunnel(makeTunnel({ local_ip: '127.0.0.1', local_port: 22 }))
    const latest = snapshotFromTunnel(
      makeTunnel({
        updated_at: '2026-01-01T00:01:00Z',
        local_ip: '127.0.0.1',
        local_port: 8080,
        options: {
          health_check: { type: 'tcp', interval_seconds: 12, timeout_seconds: 2 },
        },
      }),
    )
    const mine = cloneMergeSnapshot(orig)
    mine.localTarget = {
      mode: 'direct',
      local_ip: '127.0.0.1',
      local_port: 8080,
      health_check: { type: 'tcp', interval_seconds: 12, timeout_seconds: 2 },
    }

    const res = computeTunnelThreeWayMerge(orig, latest, mine)
    assert.equal(res.conflicts.length, 0)
    assert.equal(res.autoAdopted.length, 0)

    const applied = applyMergeChoices(res, {})
    assert.deepEqual(applied.snapshot.localTarget, {
      mode: 'direct',
      local_ip: '127.0.0.1',
      local_port: 8080,
      health_check: { type: 'tcp', interval_seconds: 12, timeout_seconds: 2 },
    })
  })

  it('11. 不可读口令与请求头提示、插件请求头丢弃/切换提示、输入不变性校验', () => {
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
    mine.remark = 'mutated-after'
    assert.equal(res.mine.remark, '')

    assert.equal(res.hasUnreadableNotice, true)
    assert.ok(res.warnings.some((w) => w.includes('HTTP 认证密码')))
    assert.ok(res.warnings.some((w) => w.includes('X-Trace')))
    assert.equal(res.conflicts.length, 1)
    assert.equal(res.conflicts[0].kind, 'header_added')

    // 甲新增了插件请求头、乙停用插件：明确给出 notice 并清除不适用头
    const pOrig = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        remote_port: null,
        custom_domains: ['p.example.com'],
        local_ip: '',
        local_port: null,
        options: { plugin: { type: 'http2http', local_addr: '127.0.0.1:8080' } },
      }),
    )
    const pLatestDirect = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        updated_at: '2026-01-01T00:01:00Z',
        remote_port: null,
        custom_domains: ['p.example.com'],
        local_ip: '127.0.0.1',
        local_port: 8080,
        options: {},
      }),
    )
    const pMineHeaders = cloneMergeSnapshot(pOrig)
    pMineHeaders.headerStates.plugin_request_headers.added.push({
      key: 'X-Plugin-Hdr',
      value: 'abc',
      allowEmpty: false,
    })

    const pResDirect = computeTunnelThreeWayMerge(pOrig, pLatestDirect, pMineHeaders)
    assert.ok(pResDirect.warnings.some((w) => w.includes('插件请求头')))
    const pAppliedDirect = applyMergeChoices(pResDirect, {})
    assert.ok(pAppliedDirect.notices.some((n) => n.includes('插件请求头')))
    assert.equal(pAppliedDirect.snapshot.headerStates.plugin_request_headers.added.length, 0)

    // 乙换成另一种也支持请求头的插件：给出核对提示
    const pLatestHttps2Http = snapshotFromTunnel(
      makeTunnel({
        type: 'http',
        updated_at: '2026-01-01T00:01:00Z',
        remote_port: null,
        custom_domains: ['p.example.com'],
        local_ip: '',
        local_port: null,
        options: { plugin: { type: 'https2http', local_addr: '127.0.0.1:8443' } },
      }),
    )
    const pResSwitch = computeTunnelThreeWayMerge(pOrig, pLatestHttps2Http, pMineHeaders)
    assert.ok(pResSwitch.warnings.some((w) => w.includes('https2http')))
    const pAppliedSwitch = applyMergeChoices(pResSwitch, {})
    assert.ok(pAppliedSwitch.notices.some((n) => n.includes('https2http')))

    const localStr = formatLocalTarget({
      mode: 'plugin',
      plugin: { type: 'https2http', local_addr: '127.0.0.1:8080' },
    })
    assert.match(localStr, /https2http/)
    assert.match(localStr, /127\.0\.0\.1:8080/)
    assert.equal(localStr.includes('{'), false)
  })
})
