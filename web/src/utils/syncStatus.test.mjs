import assert from 'node:assert/strict'
import test from 'node:test'
import { getSyncBadgeMeta, getSyncDetailInfo } from './syncStatus.ts'

const stageAt = '2026-01-01T00:00:00Z'
const applying = { status: 'applying', latest_revision: 3, applied_revision: 2 }
const downloading = { ...applying, stage: 'downloading', stage_at: stageAt }
const now = (offset) => Date.parse(stageAt) + offset * 1000

test('各步骤的标签与详情一致，未知或旧面板缺失的步骤回退为下发中', () => {
  for (const [stage, label] of [
    ['downloading', '正在下载 frp'],
    ['verifying', '正在校验'],
    ['switching', '正在切换'],
    ['checking', '正在检查'],
    [undefined, '下发中'],
    ['future_stage', '下发中'],
  ]) {
    const sync = { ...applying, stage }
    assert.deepEqual(getSyncBadgeMeta(sync, true), {
      label, spin: true, type: 'warning', iconKey: 'applying',
    })
    const detail = getSyncDetailInfo(sync, { nodeOnline: true })
    if (label === '下发中') assert.match(detail.summaryText, /正在下发并应用修订 #3/)
    else assert.ok(detail.summaryText.startsWith(label))
  }
})

test('下载计时不为负；无有效时间时不展示计时；超过两分钟只提示下载步骤', () => {
  const read = (seconds, sync = downloading) => getSyncDetailInfo(sync, { nodeOnline: true, nowMs: now(seconds) })
  assert.match(read(-30).summaryText, /已用 0 秒.*GitHub 下载约 15 MB.*最长等 15 分钟/)
  assert.match(read(119).summaryText, /已用 1 分 59 秒/)
  assert.equal(read(119).isSlowDownload, false)
  assert.equal(read(120).isSlowDownload, true)
  assert.match(read(121).summaryText, /已用 2 分 1 秒/)
  assert.doesNotMatch(read(121, { ...downloading, stage_at: 'invalid' }).summaryText, /已用/)
  assert.equal(read(121, { ...downloading, stage: 'verifying' }).isSlowDownload, false)
})

test('离线停止旋转并提示重连；非下发中不受过期步骤影响', () => {
  assert.deepEqual(getSyncDetailInfo(downloading, { nodeOnline: false, nowMs: now(200) }), {
    summaryText: '设备当前离线，重新连接后会继续。', isSlowDownload: false,
  })
  assert.equal(getSyncBadgeMeta(downloading, false).label, '设备离线')
  assert.equal(getSyncBadgeMeta(downloading, false).spin, false)
  assert.equal(getSyncBadgeMeta({ ...downloading, status: 'synced' }, false).label, '已生效')
})

test('没取得设备在线状态时不宣称仍在下载', () => {
  assert.equal(getSyncBadgeMeta(downloading, null).label, '下发中')
  assert.equal(getSyncDetailInfo(downloading, { nodeOnline: null, nowMs: now(200) }).isSlowDownload, false)
})
