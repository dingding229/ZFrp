'use strict'
const http = require('node:http')
const https = require('node:https')
let pending = new Set(), counts = { slow: 0, good: 0, released: 0 }
function fetch(url, res, depth = 0) {
  if (depth > 8) return res.destroy(new Error('too many redirects'))
  const lib = url.startsWith('https:') ? https : http
  lib.get(url, { headers: { 'User-Agent': 'zfrp-soak-test' }, timeout: 30000 }, upstream => {
    if (upstream.statusCode >= 300 && upstream.statusCode < 400 && upstream.headers.location) {
      upstream.resume(); return fetch(new URL(upstream.headers.location, url).toString(), res, depth + 1)
    }
    if (upstream.statusCode !== 200) { upstream.resume(); return res.destroy(new Error(`upstream ${upstream.statusCode}`)) }
    upstream.pipe(res)
  }).on('error', () => res.destroy())
}
http.createServer((req, res) => {
  if (req.url === '/counts') { res.end(JSON.stringify(counts)); return }
  if (req.url === '/release') {
    for (const item of pending) { pending.delete(item); counts.released++; fetch(item.url, item.res) }
    res.end('ok'); return
  }
  if (req.url.startsWith('/slow/')) {
    counts.slow++; res.writeHead(200, { 'Content-Type': 'application/octet-stream' }); res.flushHeaders()
    const item = { url: req.url.slice(6), res }; pending.add(item); res.on('close', () => pending.delete(item)); return
  }
  if (req.url.startsWith('/good/')) { counts.good++; res.writeHead(302, { Location: req.url.slice(6) }); res.end(); return }
  res.writeHead(404).end()
}).listen(8080, '0.0.0.0')
