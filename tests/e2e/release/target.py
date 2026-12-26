import http.server
import socketserver
import threading

class TCP(socketserver.BaseRequestHandler):
    def handle(self):
        while data := self.request.recv(4096):
            self.request.sendall(b'tcp:' + data)

class HTTP(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b't3-http-ok')
    def log_message(self, *args):
        pass

class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

threading.Thread(target=Server(('0.0.0.0', 9001), TCP).serve_forever, daemon=True).start()
http.server.ThreadingHTTPServer(('0.0.0.0', 9003), HTTP).serve_forever()
