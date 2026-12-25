import socketserver
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

class TCP(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.sendall(b'tcp:' + self.request.recv(1024))
class OtherTCP(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.sendall(b'other:' + self.request.recv(1024))
class UDP(socketserver.BaseRequestHandler):
    def handle(self):
        data, sock = self.request
        sock.sendto(b'udp:' + data, self.client_address)
class HTTP(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'http:e2e-payload')
for server in [socketserver.ThreadingTCPServer(('0.0.0.0', 9001), TCP), socketserver.ThreadingUDPServer(('0.0.0.0', 9002), UDP), HTTPServer(('0.0.0.0', 9003), HTTP), socketserver.ThreadingTCPServer(('0.0.0.0', 9004), OtherTCP)]:
    threading.Thread(target=server.serve_forever, daemon=True).start()
threading.Event().wait()
