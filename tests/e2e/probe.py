import socket, sys, urllib.request

kind, host, port = sys.argv[1:]
port = int(port)
if kind == 'closed':
    # Resolve separately: a DNS failure must never count as refusal.
    try:
        addresses = socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            s.settimeout(2)
            s.connect(addresses[0][4])
    except ConnectionRefusedError:
        sys.exit(0)
    except (OSError, IndexError) as exc:
        print(f'probe environment error: {exc}', file=sys.stderr)
        sys.exit(2)
    print('unexpected open port', file=sys.stderr)
    sys.exit(1)
if kind == 'http':
    req = urllib.request.Request(f'http://{host}:{port}/', headers={'Host': 'e2e.test'})
    assert urllib.request.urlopen(req, timeout=2).read() == b'http:e2e-payload'
else:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM if kind in ('tcp', 'other') else socket.SOCK_DGRAM) as s:
        s.settimeout(2)
        s.connect((host, port))
        s.sendall(b'e2e-payload')
        assert s.recv(1024) == (kind + ':e2e-payload').encode()
