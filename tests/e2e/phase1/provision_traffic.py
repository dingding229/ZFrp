"""Provision real image agents, then reuse the existing traffic assertions."""
import os
import socket
import ssl
import time
from agents import login, nodes
from auth import expect
import tunnels

c = login()
n = nodes(c)
server = expect(c, 'POST', '/frps', 201, {
    'node_id': n['frps1']['id'], 'name': 'e2e-frps',
    'public_host': 'frps1', 'bind_addr': '0.0.0.0', 'bind_port': 17000,
    'vhost_http_port': 18080, 'vhost_https_port': 18443, 'frp_version': '0.72.1',
    'allow_ports': [{'start': 12001, 'end': 12004}],
})
frpc = expect(c, 'POST', '/frpc', 201, {
    'node_id': n['frpc1']['id'], 'frps_id': server['id'], 'frp_version': '0.72.1',
})
for item in (server, frpc):
    deadline = time.monotonic() + 240
    while True:
        result = expect(c, 'GET', '/instances/' + item['id'], 200)
        if result['state'] == 'running' and result['sync']['status'] == 'synced':
            break
        if time.monotonic() >= deadline:
            raise AssertionError(f'instance did not converge: {item["id"]}, state={result["state"]}, sync={result["sync"]["status"]}')
        time.sleep(2)
os.environ.update(E2E_FRPC_ID=frpc['id'], E2E_FRPS_HOST='frps1',
                  E2E_TARGET_IP=socket.gethostbyname('target'), E2E_HTTP_PORT='18080',
                  E2E_USERNAME='admin', E2E_PASSWORD='Initial-password-34!')
tunnels.main()

# HTTPS is TLS passthrough to an independently generated, short-lived target
# certificate; SNI selects the proxy.  It is not simulated HTTP traffic.
https = expect(c, 'POST', '/tunnels', 201, {
    'frpc_id': frpc['id'], 'name': 'e2e-https', 'type': 'https',
    'local_ip': socket.gethostbyname('https-target'), 'local_port': 9004,
    'custom_domains': ['t1-e2e.invalid'],
})
def https_traffic():
    ctx = ssl._create_unverified_context()
    with socket.create_connection(('frps1', 18443), timeout=3) as raw:
        with ctx.wrap_socket(raw, server_hostname='t1-e2e.invalid') as stream:
            stream.sendall(b'GET / HTTP/1.0\r\nHost: t1-e2e.invalid\r\n\r\n')
            data = b''
            while True:
                block = stream.recv(4096)
                if not block:
                    break
                data += block
    assert b'200 OK' in data and b'http:e2e-payload' in data
from traffic import eventually, probe_tcp, tcp_refuses
eventually(https_traffic, seconds=120)
stcp = expect(c, 'POST', '/tunnels', 201, {
    'frpc_id': frpc['id'], 'name': 'e2e-stcp', 'type': 'stcp',
    'local_ip': socket.gethostbyname('target'), 'local_port': 9001,
})
visitor = expect(c, 'POST', '/visitors', 201, {
    'frpc_id': frpc['id'], 'tunnel_id': stcp['id'], 'name': 'e2e-stcp-visitor',
    'bind_addr': '0.0.0.0', 'bind_port': 19001,
})
eventually(lambda: probe_tcp('frpc1', 19001), seconds=120)
result = expect(c, 'POST', '/tunnels/batch', 200, {'action': 'disable', 'ids': [https['id'], stcp['id']]})
assert set(result['succeeded']) == {https['id'], stcp['id']} and not result['failed']
def assert_unavailable(check):
    try:
        check()
    except (OSError, AssertionError):
        return
    raise AssertionError('disabled tunnel still forwarded traffic')
eventually(lambda: assert_unavailable(https_traffic), seconds=120)
eventually(lambda: assert_unavailable(lambda: probe_tcp('frpc1', 19001)), seconds=120)
result = expect(c, 'POST', '/tunnels/batch', 200, {'action': 'enable', 'ids': [https['id'], stcp['id']]})
assert set(result['succeeded']) == {https['id'], stcp['id']} and not result['failed']
eventually(https_traffic, seconds=120)
eventually(lambda: probe_tcp('frpc1', 19001), seconds=120)
expect(c, 'DELETE', '/visitors/' + visitor['id'], 204)
eventually(lambda: tcp_refuses('frpc1', 19001), seconds=120)
result = expect(c, 'POST', '/tunnels/batch', 200, {'action': 'delete', 'ids': [https['id'], stcp['id']]})
assert set(result['succeeded']) == {https['id'], stcp['id']} and not result['failed']
print('PASS: real HTTPS TLS, STCP visitor and batch disable/enable/delete')
