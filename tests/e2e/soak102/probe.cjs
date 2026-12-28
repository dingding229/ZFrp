'use strict'
const http = require('node:http'), net = require('node:net')
const host = process.env.PROBE_HOST || 'frps'
const tcpPort = Number(process.env.PROBE_TCP_PORT || 12001)
const httpPort = Number(process.env.PROBE_HTTP_PORT || 12080)
const timeout = Number(process.env.PROBE_TIMEOUT_MS || 3000)
let tcpResult = null, httpResult = null
const deadline = setTimeout(() => { console.error('probe deadline exceeded'); process.exit(1) }, timeout + 1000)
function finish(channel, error) {
  if (channel === 'tcp') { if (tcpResult !== null) return; tcpResult = error || 'ok' }
  else { if (httpResult !== null) return; httpResult = error || 'ok' }
  if (error) console.error(`${channel}: ${error}`)
  if (tcpResult !== null && httpResult !== null) {
    clearTimeout(deadline)
    process.exit(tcpResult === 'ok' && httpResult === 'ok' ? 0 : 1)
  }
}
const s = net.connect({ host, port: tcpPort }); s.setTimeout(timeout)
let tcp = Buffer.alloc(0)
s.on('connect', () => s.write('probe'))
s.on('data', b => { tcp = Buffer.concat([tcp, b]); if (tcp.length > 9) { finish('tcp', 'oversized response'); s.destroy() } })
s.on('end', () => { finish('tcp', tcp.equals(Buffer.from('tcp:probe')) ? null : 'EOF or incomplete response'); s.destroy() })
s.on('close', () => finish('tcp', 'closed before complete response'))
s.on('error', e => finish('tcp', e.message))
s.on('timeout', () => { finish('tcp', 'timeout'); s.destroy() })
const req = http.get({ host, port: httpPort, path: '/', headers: { Host: 'soak.test' }, timeout }, res => {
  let body = ''
  res.on('data', c => { body += c; if (body.length > 1024) { finish('http', 'oversized response'); req.destroy() } })
  res.on('end', () => finish('http', res.complete && res.statusCode === 200 && body === 'soak-http-ok' ? null : 'incomplete or invalid response'))
  res.on('aborted', () => finish('http', 'response aborted'))
  res.on('error', e => finish('http', e.message))
  res.on('close', () => { if (!res.complete) finish('http', 'response closed early') })
})
req.on('error', e => finish('http', e.message)); req.on('timeout', () => { finish('http', 'timeout'); req.destroy() })
