import socket, sys, urllib.request
kind, host, port = sys.argv[1:]
port = int(port)
if kind == 'http':
    req = urllib.request.Request(f'http://{host}:{port}/', headers={'Host': 'e2e.test'})
    assert urllib.request.urlopen(req, timeout=2).read() == b'http:e2e-payload'
else:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM if kind == 'tcp' else socket.SOCK_DGRAM) as s:
        s.settimeout(2)
        s.connect((host, port))
        s.sendall(b'e2e-payload')
        assert s.recv(1024) == (kind + ':e2e-payload').encode()
