"""Private TCP, UDP and HTTP echo targets for real frp traffic."""
import http.server
import os
import ssl
import socketserver
import threading
import io
import tarfile
import hashlib

buffer = io.BytesIO()
with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
    script = b"#!/bin/sh\nif [ \"$1\" = verify ]; then exit 0; fi\nexit 42\n"
    for name in ("frps", "frpc"):
        entry = tarfile.TarInfo("fixture/" + name)
        entry.mode = 0o755
        entry.size = len(script)
        archive.addfile(entry, io.BytesIO(script))
broken_archive = buffer.getvalue()
with open("/work/g3-archive-sha", "w") as output:
    output.write(hashlib.sha256(broken_archive).hexdigest())

class TCP(socketserver.BaseRequestHandler):
    def handle(self):
        while data := self.request.recv(65536):
            self.request.sendall(b'tcp:' + data)

class UDP(socketserver.BaseRequestHandler):
    def handle(self):
        data, sock = self.request
        sock.sendto(b'udp:' + data, self.client_address)

class HTTP(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        data = broken_archive if self.path.startswith('/fixture/') else b'http:e2e-payload'
        self.send_response(200)
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def log_message(self, *args):
        pass

class ThreadTCP(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

class ThreadUDP(socketserver.ThreadingUDPServer):
    allow_reuse_address = True
    daemon_threads = True

if os.environ.get('E2E_HTTPS'):
    server = http.server.ThreadingHTTPServer(('0.0.0.0', 9004), HTTP)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain('/tmp/e2e.crt', '/tmp/e2e.key')
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
    raise SystemExit

servers = [ThreadTCP(('0.0.0.0', 9001), TCP), ThreadUDP(('0.0.0.0', 9002), UDP),
           http.server.ThreadingHTTPServer(('0.0.0.0', 9003), HTTP)]
for server in servers:
    threading.Thread(target=server.serve_forever, daemon=True).start()
threading.Event().wait()
