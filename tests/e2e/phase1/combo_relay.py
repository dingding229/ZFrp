"""Transparent TCP/WebSocket fault relay for the isolated real-agent fixture.

When armed, it drops the first complete agent result frame, marks the link
unavailable, and records only its command ID. No panel protocol data is forged.
"""
import json
import select
import socket
import socketserver
from pathlib import Path

work = Path('/work')

def frames(buffer):
    while len(buffer) >= 2:
        length = buffer[1] & 127
        extra = 0 if length < 126 else (2 if length == 126 else 8)
        if len(buffer) < 2 + extra:
            return
        if extra:
            length = int.from_bytes(buffer[2:2 + extra], 'big')
        masked = bool(buffer[1] & 128)
        header = 2 + extra + (4 if masked else 0)
        if length > 8 * 1024 * 1024:
            raise ValueError('frame too large')
        if len(buffer) < header + length:
            return
        raw = bytes(buffer[:header + length])
        del buffer[:header + length]
        payload = raw[header:]
        if masked:
            key = raw[header - 4:header]
            payload = bytes(b ^ key[i % 4] for i, b in enumerate(payload))
        yield raw, payload

class Handler(socketserver.BaseRequestHandler):
    def handle(self):
        if (work / 'offline').exists():
            return
        try:
            upstream = socket.create_connection(('panel', 8080), timeout=5)
        except OSError:
            return
        with upstream:
            client = self.request
            client.settimeout(10)
            header = b''
            while b'\r\n\r\n' not in header:
                chunk = client.recv(65536)
                if not chunk or len(header) > 65536:
                    return
                header += chunk
            request, rest = header.split(b'\r\n\r\n', 1)
            ws = b'upgrade: websocket' in request.lower()
            upstream.sendall(request + b'\r\n\r\n' + rest)
            client.settimeout(None)
            upstream.settimeout(None)
            buf = bytearray()
            while not (work / 'offline').exists():
                readable, _, _ = select.select([client, upstream], [], [], 1)
                for src in readable:
                    data = src.recv(65536)
                    if not data:
                        return
                    if src is upstream or not ws:
                        (client if src is upstream else upstream).sendall(data)
                        continue
                    buf.extend(data)
                    for raw, payload in frames(buf):
                        if (work / 'hold').exists():
                            try:
                                env = json.loads(payload)
                            except (ValueError, UnicodeDecodeError):
                                env = {}
                            if env.get('type') == 'result' and env.get('reply_to'):
                                (work / 'offline').write_text('1')
                                (work / 'hold').unlink(missing_ok=True)
                                (work / 'held.json').write_text(json.dumps({'command_id': env['reply_to']}))
                                return
                        upstream.sendall(raw)

class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

Server(('0.0.0.0', 8080), Handler).serve_forever()
