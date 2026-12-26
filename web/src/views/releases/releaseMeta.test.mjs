import test from 'node:test'
import assert from 'node:assert/strict'

const { describeReleaseSupportHint, describeUpgradeItemStatus } = await import('./releaseMeta.ts')

test('describeReleaseSupportHint 区分低于最低版本、校验异常与已知严重问题禁用原因', () => {
  const baseline = '0.72.1'

  const belowMin = describeReleaseSupportHint(
    { version: '0.71.0', support: 'blocked', prerelease: false, published_at: '2026-01-01T00:00:00Z', notes_url: 'https://example.com', platforms: ['linux/amd64'] },
    baseline,
    null,
  )
  assert.ok(belowMin.includes('低于最低支持版本'))
  assert.ok(belowMin.includes('v0.72.1'))

  const checksumMismatch = describeReleaseSupportHint(
    { version: '0.72.2', support: 'blocked', prerelease: false, published_at: '2026-01-02T00:00:00Z', notes_url: 'https://example.com', platforms: ['linux/amd64'] },
    baseline,
    'checksum_changed',
  )
  assert.ok(checksumMismatch.includes('SHA-256 校验值发生变化'))

  const knownIssue = describeReleaseSupportHint(
    { version: '0.73.0', support: 'blocked', prerelease: false, published_at: '2026-01-03T00:00:00Z', notes_url: 'https://example.com', platforms: ['linux/amd64'] },
    baseline,
    null,
  )
  assert.ok(knownIssue.includes('已知严重问题'))
})

test('describeUpgradeItemStatus 同版本 succeeded 显示无需切换文案', () => {
  assert.equal(describeUpgradeItemStatus('succeeded', '0.72.1', '0.72.1'), '当前已是目标版本，无需切换')
  assert.equal(describeUpgradeItemStatus('succeeded', '0.71.0', '0.72.1'), '切换成功并已恢复运行')
  assert.equal(describeUpgradeItemStatus('succeeded', null, '0.72.1'), '切换成功并已恢复运行')
})
