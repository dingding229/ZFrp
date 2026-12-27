'use strict'
const http = require('node:http'), net = require('node:net')
let done = 0, failed = false
function finish(err) { if (err) { console.error(err); failed = true } if (++done === 2) process.exit(failed ? 1 : 0) }
const s = net.connect({ host: 'frps', port: 12001 }); s.setTimeout(3000)
s.on('connect', () => s.write('probe')); s.on('data', b => { s.destroy(); finish(b.toString() === 'tcp:probe' ? null : 'bad TCP payload') })
s.on('error', e => finish(e.message)); s.on('timeout', () => { s.destroy(); finish('TCP timeout') })
const req = http.get({ host: 'frps', port: 12080, path: '/', headers: { Host: 'soak.test' }, timeout: 3000 }, res => {
  let body = ''; res.on('data', c => { body += c }); res.on('end', () => finish(res.statusCode === 200 && body === 'soak-http-ok' ? null : 'bad HTTP response'))
})
req.on('error', e => finish(e.message)); req.on('timeout', () => req.destroy(new Error('HTTP timeout')))
