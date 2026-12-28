'use strict'
const http = require('node:http'), net = require('node:net')
net.createServer(s => {
  let data = Buffer.alloc(0)
  s.on('data', chunk => {
    data = Buffer.concat([data, chunk])
    if (data.length >= 5) s.end(Buffer.concat([Buffer.from('tcp:'), data]))
  })
}).listen(9001, '0.0.0.0')
http.createServer((_req, res) => res.end('soak-http-ok')).listen(9003, '0.0.0.0')
