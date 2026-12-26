"""Traffic assertions for the real frp agents/target; not run by auth suite."""
import http.client
import secrets
import socket
import time


def probe_tcp(host, port, timeout=3):
    payload = ('tcp-' + secrets.token_hex(16)).encode()
    with socket.create_connection((host, port), timeout=timeout) as stream:
        stream.settimeout(timeout)
        stream.sendall(payload)
        actual = b''
        while len(actual) < len(payload) + 4:
            part = stream.recv(4096)
            if not part:
                break
            actual += part
    assert actual == b'tcp:' + payload, (actual, payload)


def probe_udp(host, port, timeout=3):
    payload = ('udp-' + secrets.token_hex(16)).encode()
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as stream:
        stream.settimeout(timeout)
        stream.connect((host, port))
        stream.send(payload)
        actual = stream.recv(4096)
    assert actual == b'udp:' + payload, (actual, payload)


def probe_http(host, port, domain, timeout=3):
    conn = http.client.HTTPConnection(host, port, timeout=timeout)
    try:
        conn.request('GET', '/', headers={'Host': domain})
        response = conn.getresponse()
        body = response.read()
        assert (response.status, body) == (200, b'http:e2e-payload'), (response.status, body)
    finally:
        conn.close()


def eventually(check, seconds=60):
    deadline = time.monotonic() + seconds
    while True:
        try:
            return check()
        except (AssertionError, OSError, http.client.HTTPException):
            if time.monotonic() >= deadline:
                raise
            time.sleep(1)


def tcp_refuses(host, port, repetitions=5):
    # A connection succeeds -> failure; timeout alone is not proof of explicit refusal.
    for _ in range(repetitions):
        try:
            with socket.create_connection((host, port), timeout=2):
                raise AssertionError(f'{host}:{port} unexpectedly accepted a connection')
        except ConnectionRefusedError:
            pass
        time.sleep(1)
