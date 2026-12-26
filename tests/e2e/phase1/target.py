"""Private TCP, UDP and HTTP echo targets for real frp traffic."""
import http.server
import socketserver
import threading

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
        data = b'http:e2e-payload'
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

servers = [ThreadTCP(('0.0.0.0', 9001), TCP), ThreadUDP(('0.0.0.0', 9002), UDP),
           http.server.ThreadingHTTPServer(('0.0.0.0', 9003), HTTP)]
for server in servers:
    threading.Thread(target=server.serve_forever, daemon=True).start()
threading.Event().wait()
