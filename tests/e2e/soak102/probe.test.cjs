'use strict'
const { test } = require('node:test'), assert = require('node:assert/strict')
const net = require('node:net'), http = require('node:http'), { spawn } = require('node:child_process')
const path = require('node:path')
async function run(tcpMode, httpMode) {
  const tcp = net.createServer(s => s.once('data', () => {
    if (tcpMode === 'hang') return
    if (tcpMode === 'empty') s.end()
    else if (tcpMode === 'partial') s.end('tcp:')
    else s.end('tcp:probe')
  }))
  const web = http.createServer((_q, r) => {
    if (httpMode === 'truncated') { r.writeHead(200, { 'Content-Length': '12' }); r.write('soak'); setTimeout(() => r.destroy(), 20) }
    else r.end('soak-http-ok')
  })
  await Promise.all([new Promise(r => tcp.listen(0, '127.0.0.1', r)), new Promise(r => web.listen(0, '127.0.0.1', r))])
  try {
    const child = spawn(process.execPath, [path.join(__dirname, 'probe.cjs')], { env: { ...process.env, PROBE_HOST: '127.0.0.1', PROBE_TCP_PORT: String(tcp.address().port), PROBE_HTTP_PORT: String(web.address().port), PROBE_TIMEOUT_MS: '1000' }, stdio: 'ignore' })
    return await new Promise((resolve, reject) => { child.on('error', reject); child.on('exit', (code, signal) => resolve({ code, signal })) })
  } finally { tcp.close(); web.close() }
}
test('both exact complete responses pass', async () => assert.deepEqual(await run('full', 'full'), { code: 0, signal: null }))
test('clean TCP EOF without data fails', async () => assert.deepEqual(await run('empty', 'full'), { code: 1, signal: null }))
test('partial TCP response then EOF fails', async () => assert.deepEqual(await run('partial', 'full'), { code: 1, signal: null }))
test('HTTP response truncated mid-body fails', async () => assert.deepEqual(await run('full', 'truncated'), { code: 1, signal: null }))
test('TCP timeout fails', async () => assert.deepEqual(await run('hang', 'full'), { code: 1, signal: null }))
