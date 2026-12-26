import test from 'node:test'
import assert from 'node:assert/strict'

const { MAX_TRAFFIC_BUCKETS, buildTrafficBucketsWithMeta } = await import('./trafficTime.ts')

test('1440 小时窗口超限时保留最新 1000 个小时桶', () => {
  const fromMs = Date.UTC(2026, 0, 1, 0, 0, 0)
  const toMs = fromMs + 1440 * 3_600_000
  const points = Array.from({ length: 1440 }, (_, i) => ({
    at: new Date(fromMs + i * 3_600_000).toISOString(),
    bytes_in: i + 1,
    bytes_out: (i + 1) * 2,
    max_conns: 10,
  }))

  const res = buildTrafficBucketsWithMeta(points, 'hour', fromMs, toMs, 'UTC')
  assert.equal(res.truncated, true)
  assert.equal(res.buckets.length, MAX_TRAFFIC_BUCKETS)
  assert.equal(res.effectiveFromMs, fromMs + (1440 - MAX_TRAFFIC_BUCKETS) * 3_600_000)
  assert.equal(res.effectiveToMs, toMs)
  assert.equal(res.buckets[0].bytesIn, 441)
  assert.equal(res.buckets[res.buckets.length - 1].bytesIn, 1440)
})

test('1440 小时窗口内仅最近 10 天（240 点）有数据时仍保留全部最新数据', () => {
  const fromMs = Date.UTC(2026, 0, 1, 0, 0, 0)
  const toMs = fromMs + 1440 * 3_600_000
  const startDataIdx = 1440 - 240
  const points = Array.from({ length: 240 }, (_, k) => {
    const idx = startDataIdx + k
    return {
      at: new Date(fromMs + idx * 3_600_000).toISOString(),
      bytes_in: 1000 + k,
      bytes_out: 2000 + k,
      max_conns: 5,
    }
  })

  const res = buildTrafficBucketsWithMeta(points, 'hour', fromMs, toMs, 'UTC')
  assert.equal(res.truncated, true)
  assert.equal(res.buckets.length, MAX_TRAFFIC_BUCKETS)
  const nonMissing = res.buckets.filter((b) => !b.missing)
  assert.equal(nonMissing.length, 240)
  assert.equal(nonMissing[0].bytesIn, 1000)
  assert.equal(nonMissing[239].bytesIn, 1239)
  assert.equal(res.buckets[0].missing, true)
})

test('1050 天窗口超限时保留最新 1000 个自然日桶', () => {
  const fromMs = Date.UTC(2023, 0, 1, 0, 0, 0)
  const toMs = fromMs + 1050 * 86_400_000
  const points = Array.from({ length: 1050 }, (_, i) => ({
    at: new Date(fromMs + i * 86_400_000).toISOString(),
    bytes_in: i + 10,
    bytes_out: i + 20,
    max_conns: 1,
  }))

  const res = buildTrafficBucketsWithMeta(points, 'day', fromMs, toMs, 'UTC')
  assert.equal(res.truncated, true)
  assert.equal(res.buckets.length, MAX_TRAFFIC_BUCKETS)
  assert.equal(res.buckets[0].bytesIn, 60)
  assert.equal(res.buckets[res.buckets.length - 1].bytesIn, 1059)
})
