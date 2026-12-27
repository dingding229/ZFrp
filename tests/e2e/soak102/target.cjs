'use strict'
const http = require('node:http'), net = require('node:net')
net.createServer(s => s.on('data', data => s.write(Buffer.concat([Buffer.from('tcp:'), data])))).listen(9001, '0.0.0.0')
http.createServer((_req, res) => res.end('soak-http-ok')).listen(9003, '0.0.0.0')
